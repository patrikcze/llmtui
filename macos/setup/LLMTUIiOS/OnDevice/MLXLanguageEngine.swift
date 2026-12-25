#if LOCAL_MLX
import Foundation
import MLX
import MLXLLM
import MLXLMCommon
import MLXNN
import os
import Tokenizers

/// Runs the pinned MLX pack with MLX Swift directly. Everything native lives
/// on this actor's own serial queue: never the main actor, and never a
/// thread of Swift's shared pool, which long GPU waits would block.
actor MLXLanguageEngine: LocalEngine {
    private let queue = DispatchSerialQueue(label: "llmtui.on-device.mlx", qos: .userInitiated)
    nonisolated var unownedExecutor: UnownedSerialExecutor { queue.asUnownedSerialExecutor() }

    private var context: ModelContext?
    private var sampling: LocalSampling?

    /// Freed buffers MLX may keep for reuse. Small: on a phone the memory
    /// matters more than the reallocation cost.
    private static let cacheLimit = 32 * 1024 * 1024

    func load(_ model: LocalEngineModel) async throws {
        if let reason = LocalBuild.downloadedUnavailable { throw LocalModelError.engineUnavailable(reason) }
        Memory.cacheLimit = Self.cacheLimit
        do {
            // The text factory reads local files only; the vision tower in
            // the weights file is dropped before it is materialized.
            let loaded = try await withError {
                try await LLMModelFactory.shared.load(from: model.directory, using: LocalTokenizerLoader())
            }
            try Task.checkCancellation()
            try Self.assertTransformed(loaded, entry: model.entry)
            context = loaded
            sampling = model.entry.sampling
        } catch {
            context = nil
            release()
            if error is CancellationError || Task.isCancelled { throw CancellationError() }
            if error is LocalModelError { throw error }
            throw LocalModelError.incompatible("MLX could not load it (\(type(of: error)))")
        }
    }

    /// The pack answers wrongly without its Hadamard transforms, so a model
    /// loaded without them must not generate.
    private static func assertTransformed(_ context: ModelContext, entry: LocalCatalogEntry) throws {
        guard entry.modelType == "prism_hadamard_qwen35" else { return }
        guard context.model is PrismHadamardQwen35Model,
              context.model.leafModules().flattened().contains(where: { $0.1 is HadamardQuantizedLinear }) else {
            throw LocalModelError.incompatible("its Hadamard layers were not set up")
        }
    }

    func generate(
        _ request: LocalTurnRequest, gate: LocalComputeGate,
        emit: @escaping @Sendable (LocalEvent) async -> Void
    ) async throws -> LocalTurnOutcome {
        guard let context, let sampling else { throw LocalModelError.generation("no model is loaded") }
        defer {
            // Submitted work finishes before this call returns.
            Stream.gpu.synchronize()
            Memory.clearCache()
        }
        do {
            return try await withError { try await self.stream(request, context: context, sampling: sampling, gate: gate, emit: emit) }
        } catch {
            if error is CancellationError || Task.isCancelled { throw CancellationError() }
            if error is LocalModelError { throw error }
            throw LocalModelError.generation(String(describing: type(of: error)))
        }
    }

    private func stream(
        _ request: LocalTurnRequest, context: ModelContext, sampling: LocalSampling, gate: LocalComputeGate,
        emit: @escaping @Sendable (LocalEvent) async -> Void
    ) async throws -> LocalTurnOutcome {
        let tokenizer = context.tokenizer
        var tokens: [Int] = []
        let fitted = try await LocalPromptBudget.fit(request.messages, limits: request.limits) { messages in
            tokens = try Self.render(messages, instructions: request.instructions, tokenizer: tokenizer)
            return tokens.count
        }
        tokens = try Self.render(fitted.messages, instructions: request.instructions, tokenizer: tokenizer)
        if fitted.trimmedTurns > 0 { await emit(.trimmed(turns: fitted.trimmedTurns)) }
        try await gate.pass()

        var parameters = GenerateParameters(
            maxTokens: request.limits.replyTokens,
            temperature: sampling.temperature, topP: sampling.topP, topK: sampling.topK, minP: sampling.minP,
            repetitionPenalty: sampling.repeatPenalty == 1 ? nil : sampling.repeatPenalty, repetitionContextSize: LocalSampling.penaltyWindow,
            presencePenalty: sampling.presencePenalty == 0 ? nil : sampling.presencePenalty, presenceContextSize: LocalSampling.penaltyWindow
        )
        parameters.prefill.stepSize = request.limits.prefillBatch

        // A new cache for every reply: nothing carries over between chats.
        // Prefill runs here and stops between chunks when cancelled.
        let prefill = LocalSignposts.signposter.beginInterval("Prefill")
        var iterator: TokenIterator
        do {
            iterator = try TokenIterator(input: LMInput(tokens: MLXArray(tokens)), model: context.model, parameters: parameters)
            LocalSignposts.signposter.endInterval("Prefill", prefill)
        } catch {
            LocalSignposts.signposter.endInterval("Prefill", prefill)
            throw error
        }

        var stops = context.configuration.eosTokenIds
        if let eos = tokenizer.eosTokenId { stops.insert(eos) }
        var detokenizer = tokenizer.makeStreamingDetokenizer()
        var pending = ""
        var generated = 0
        var ended = false
        var lastEmit = ContinuousClock.now
        while true {
            if !gate.isOpen { try await gate.pass() }
            try Task.checkCancellation()
            guard let token = iterator.next() else { break }
            if stops.contains(token) { ended = true; break }
            generated += 1
            detokenizer.append(token: token)
            // Holds back bytes until a whole character is there.
            if let text = detokenizer.next() { pending += text }
            if !pending.isEmpty, ContinuousClock.now - lastEmit > .milliseconds(60) {
                // Awaited, so a busy UI slows the generator down.
                await emit(.append(pending))
                pending = ""
                lastEmit = .now
            }
        }
        if let rest = detokenizer.finish() { pending += rest }
        if !pending.isEmpty { await emit(.append(pending)) }
        return LocalTurnOutcome(finish: ended ? .complete : .limit, usage: LocalUsage(promptTokens: tokens.count, replyTokens: generated))
    }

    /// The pack's own template with thinking turned off, which closes the
    /// think block in the prompt so the model does not generate one.
    static func render(_ messages: [LocalPromptMessage], instructions: String, tokenizer: any MLXLMCommon.Tokenizer) throws -> [Int] {
        var all: [[String: any Sendable]] = []
        if !instructions.isEmpty { all.append(["role": "system", "content": instructions]) }
        all += messages.map { ["role": $0.role.rawValue, "content": BonsaiTemplate.neutralized($0.text)] }
        return try tokenizer.applyChatTemplate(messages: all, tools: nil, additionalContext: ["enable_thinking": false])
    }

    func unload() async {
        context = nil
        release()
    }

    private func release() {
        guard LocalBuild.downloadedUnavailable == nil else { return }
        Stream.gpu.synchronize()
        Memory.clearCache()
    }
}

/// Reads the tokenizer from the verified folder. `modelFolder` is
/// swift-transformers' local-only path: it never contacts the Hub.
nonisolated struct LocalTokenizerLoader: TokenizerLoader {
    func load(from directory: URL) async throws -> any MLXLMCommon.Tokenizer {
        LocalTokenizer(upstream: try await AutoTokenizer.from(modelFolder: directory))
    }
}

nonisolated struct LocalTokenizer: MLXLMCommon.Tokenizer {
    let upstream: any Tokenizers.Tokenizer

    func encode(text: String, addSpecialTokens: Bool) -> [Int] { upstream.encode(text: text, addSpecialTokens: addSpecialTokens) }
    func decode(tokenIds: [Int], skipSpecialTokens: Bool) -> String { upstream.decode(tokens: tokenIds, skipSpecialTokens: skipSpecialTokens) }
    func convertTokenToId(_ token: String) -> Int? { upstream.convertTokenToId(token) }
    func convertIdToToken(_ id: Int) -> String? { upstream.convertIdToToken(id) }
    var bosToken: String? { upstream.bosToken }
    var eosToken: String? { upstream.eosToken }
    var unknownToken: String? { upstream.unknownToken }

    func applyChatTemplate(messages: [[String: any Sendable]], tools: [[String: any Sendable]]?, additionalContext: [String: any Sendable]?) throws -> [Int] {
        do {
            return try upstream.applyChatTemplate(messages: messages, tools: tools, additionalContext: additionalContext)
        } catch Tokenizers.TokenizerError.missingChatTemplate {
            throw MLXLMCommon.TokenizerError.missingChatTemplate
        }
    }
}
#endif
