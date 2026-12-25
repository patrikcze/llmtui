#if LOCAL_GGUF
import Foundation
import llama
import os

/// Runs the pinned Q2_0 file with llama.cpp, in the comparison target only.
/// llama.cpp's release archive has no Simulator library, so this target
/// builds for devices only. Every native handle belongs to this actor's serial queue. llama.cpp's
/// abort callback works on the CPU only, so cancellation is checked between
/// small batches instead: a cancelled prompt ends within one batch.
actor GGUFLanguageEngine: LocalEngine {
    private let queue = DispatchSerialQueue(label: "llmtui.on-device.gguf", qos: .userInitiated)
    nonisolated var unownedExecutor: UnownedSerialExecutor { queue.asUnownedSerialExecutor() }

    private var model: OpaquePointer?
    private var sampling: LocalSampling?
    /// "Metal" or "CPU", as actually configured.
    private(set) var computeBackend = "none"

    private static let setUp: Void = {
        // llama.cpp prints model details and paths by default.
        llama_log_set({ _, _, _ in }, nil)
        llama_backend_init()
    }()

    func load(_ local: LocalEngineModel) async throws {
        _ = Self.setUp
        free()
        var parameters = llama_model_default_params()
        parameters.n_gpu_layers = llama_supports_gpu_offload() ? -1 : 0
        let cancelled = CancellationFlag()
        // Returning false makes llama.cpp stop loading.
        parameters.progress_callback = { _, data in
            guard let data else { return true }
            return !Unmanaged<CancellationFlag>.fromOpaque(data).takeUnretainedValue().isSet
        }
        let path = local.directory.appending(path: local.entry.weightsFile).path
        let loaded = await withTaskCancellationHandler {
            withExtendedLifetime(cancelled) {
                parameters.progress_callback_user_data = Unmanaged.passUnretained(cancelled).toOpaque()
                return llama_model_load_from_file(path, parameters)
            }
        } onCancel: { cancelled.set() }
        if Task.isCancelled {
            if let loaded { llama_model_free(loaded) }
            throw CancellationError()
        }
        guard let loaded else { throw LocalModelError.incompatible("llama.cpp could not load it") }
        guard Self.metadata(loaded, "general.architecture") == local.entry.modelType else {
            llama_model_free(loaded)
            throw LocalModelError.incompatible("unexpected architecture")
        }
        model = loaded
        sampling = local.entry.sampling
        computeBackend = parameters.n_gpu_layers == 0 ? "CPU" : "Metal"
    }

    private static func metadata(_ model: OpaquePointer, _ key: String) -> String? {
        var buffer = [CChar](repeating: 0, count: 256)
        guard llama_model_meta_val_str(model, key, &buffer, buffer.count) >= 0 else { return nil }
        return String(cString: buffer)
    }

    func generate(
        _ request: LocalTurnRequest, gate: LocalComputeGate,
        emit: @escaping @Sendable (LocalEvent) async -> Void
    ) async throws -> LocalTurnOutcome {
        guard let model, let sampling, let vocabulary = llama_model_get_vocab(model) else { throw LocalModelError.generation("no model is loaded") }
        let fitted = try await LocalPromptBudget.fit(request.messages, limits: request.limits) {
            try Self.tokenize(BonsaiTemplate.render($0, instructions: request.instructions), vocabulary).count
        }
        var tokens = try Self.tokenize(BonsaiTemplate.render(fitted.messages, instructions: request.instructions), vocabulary)
        if fitted.trimmedTurns > 0 { await emit(.trimmed(turns: fitted.trimmedTurns)) }
        try await gate.pass()

        // A new context for every reply clears the attention cache and the
        // recurrent state together; the weights stay loaded.
        var parameters = llama_context_default_params()
        parameters.n_ctx = UInt32(request.limits.contextTokens)
        parameters.n_batch = UInt32(request.limits.prefillBatch)
        parameters.n_ubatch = UInt32(request.limits.prefillBatch)
        parameters.n_seq_max = 1
        parameters.no_perf = true
        let threads = Int32(max(1, min(4, ProcessInfo.processInfo.activeProcessorCount - 2)))
        parameters.n_threads = threads
        parameters.n_threads_batch = threads
        guard let context = llama_init_from_model(model, parameters) else { throw LocalModelError.notEnoughMemory }
        let sampler = Self.makeSampler(sampling, vocabulary)
        defer {
            llama_synchronize(context)
            llama_sampler_free(sampler)
            llama_free(context)
        }

        let prefill = LocalSignposts.signposter.beginInterval("Prefill")
        do {
            defer { LocalSignposts.signposter.endInterval("Prefill", prefill) }
            for start in stride(from: 0, to: tokens.count, by: request.limits.prefillBatch) {
                try await gate.pass()
                let count = min(request.limits.prefillBatch, tokens.count - start)
                try tokens.withUnsafeMutableBufferPointer { buffer in
                    try Self.decode(context, buffer.baseAddress! + start, count)
                }
                await Task.yield()
            }
        }

        var decoder = UTF8Stream()
        var pending = ""
        var generated = 0
        var ended = false
        var lastEmit = ContinuousClock.now
        while generated < request.limits.replyTokens {
            if !gate.isOpen { try await gate.pass() }
            try Task.checkCancellation()
            var token = llama_sampler_sample(sampler, context, -1)
            if llama_vocab_is_eog(vocabulary, token) { ended = true; break }
            generated += 1
            pending += decoder.append(Self.piece(token, vocabulary))
            if !pending.isEmpty, ContinuousClock.now - lastEmit > .milliseconds(60) {
                await emit(.append(pending))
                pending = ""
                lastEmit = .now
            }
            guard generated < request.limits.replyTokens else { break }
            try Self.decode(context, &token, 1)
        }
        pending += decoder.finish()
        if !pending.isEmpty { await emit(.append(pending)) }
        return LocalTurnOutcome(finish: ended ? .complete : .limit, usage: LocalUsage(promptTokens: tokens.count, replyTokens: generated))
    }

    private static func decode(_ context: OpaquePointer, _ tokens: UnsafeMutablePointer<llama_token>, _ count: Int) throws {
        switch llama_decode(context, llama_batch_get_one(tokens, Int32(count))) {
        case 0: return
        case 1: throw LocalModelError.contextOverflow
        case let code: throw LocalModelError.generation("llama.cpp error \(code)")
        }
    }

    static func tokenize(_ text: String, _ vocabulary: OpaquePointer) throws -> [llama_token] {
        let bytes = Int32(text.utf8.count)
        var tokens = [llama_token](repeating: 0, count: Int(bytes) + 8)
        let count = llama_tokenize(vocabulary, text, bytes, &tokens, Int32(tokens.count), false, true)
        guard count >= 0 else { throw LocalModelError.generation("the prompt could not be tokenized") }
        return Array(tokens.prefix(Int(count)))
    }

    /// Control tokens are not rendered, so they never show in a reply.
    private static func piece(_ token: llama_token, _ vocabulary: OpaquePointer) -> [UInt8] {
        var buffer = [CChar](repeating: 0, count: 64)
        var count = llama_token_to_piece(vocabulary, token, &buffer, Int32(buffer.count), 0, false)
        if count < 0 {
            buffer = [CChar](repeating: 0, count: Int(-count))
            count = llama_token_to_piece(vocabulary, token, &buffer, Int32(buffer.count), 0, false)
        }
        return buffer.prefix(Int(max(count, 0))).map { UInt8(bitPattern: $0) }
    }

    private static func makeSampler(_ sampling: LocalSampling, _ vocabulary: OpaquePointer) -> UnsafeMutablePointer<llama_sampler>? {
        let chain = llama_sampler_chain_init(llama_sampler_chain_default_params())
        llama_sampler_chain_add(chain, llama_sampler_init_penalties(
            llama_vocab_n_tokens(vocabulary), Int32(LocalSampling.penaltyWindow), sampling.repeatPenalty, 0, sampling.presencePenalty
        ))
        llama_sampler_chain_add(chain, llama_sampler_init_top_k(Int32(sampling.topK)))
        llama_sampler_chain_add(chain, llama_sampler_init_top_p(sampling.topP, 1))
        llama_sampler_chain_add(chain, llama_sampler_init_min_p(sampling.minP, 1))
        llama_sampler_chain_add(chain, llama_sampler_init_temp(sampling.temperature))
        llama_sampler_chain_add(chain, llama_sampler_init_dist(UInt32.random(in: 0 ..< UInt32.max)))
        return chain
    }

    func unload() async { free() }

    private func free() {
        if let model { llama_model_free(model) }
        model = nil
        computeBackend = "none"
    }

    deinit { if let model { llama_model_free(model) } }
}

private nonisolated final class CancellationFlag: Sendable {
    private let value = OSAllocatedUnfairLock(initialState: false)
    var isSet: Bool { value.withLock { $0 } }
    func set() { value.withLock { $0 = true } }
}
#endif
