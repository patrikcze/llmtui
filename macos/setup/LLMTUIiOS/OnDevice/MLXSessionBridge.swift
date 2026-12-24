#if LOCAL_MLX && canImport(FoundationModels)
import Foundation
import FoundationModels
import MLXFoundationModels
import MLXLLM
import MLXLMCommon
import os

/// The same verified MLX pack behind Apple's session API (iOS 27).
///
/// Not selectable in the app: the opt-in integration suite runs it beside
/// the direct engine. The pinned bridge passes the generator one sampling
/// mode (top-k or top-p, not both) and no presence penalty, so it cannot
/// use the model's recommended sampler, which direct MLX can. It also keeps
/// its own process-wide model cache, so it must never run while the direct
/// engine holds the weights. See iOS-Architecture.md.
@available(iOS 27.0, *)
nonisolated final class MLXSessionBridge: LocalEngine {
    private let loaded = OSAllocatedUnfairLock<(model: MLXLanguageModel, sampling: LocalSampling)?>(initialState: nil)

    func load(_ model: LocalEngineModel) async throws {
        if let reason = LocalBuild.downloadedUnavailable { throw LocalModelError.engineUnavailable(reason) }
        let bridge = Self.model(for: model)
        try await bridge.preload()
        loaded.withLock { $0 = (bridge, model.entry.sampling) }
    }

    /// Both closures use the verified folder: there is no downloader to
    /// fall back to.
    static func model(for model: LocalEngineModel) -> MLXLanguageModel {
        let directory = model.directory
        return MLXLanguageModel(
            configuration: ModelConfiguration(directory: directory),
            capabilities: [],
            weightsLocation: { _ in directory },
            load: { _, _ in try await LLMModelFactory.shared.loadContainer(from: directory, using: LocalTokenizerLoader()) }
        )
    }

    /// The closest the bridge gets to the recommended sampler.
    static func options(_ sampling: LocalSampling, replyTokens: Int) -> GenerationOptions {
        GenerationOptions(samplingMode: .random(probabilityThreshold: Double(sampling.topP)), temperature: Double(sampling.temperature), maximumResponseTokens: replyTokens)
    }

    func generate(_ request: LocalTurnRequest, gate: LocalComputeGate, emit: @escaping @Sendable (LocalEvent) async -> Void) async throws -> LocalTurnOutcome {
        guard let (bridge, sampling) = loaded.withLock({ $0 }) else { throw LocalModelError.generation("no model is loaded") }
        try await gate.pass()
        let session = LanguageModelSession(
            model: bridge, tools: [],
            transcript: Transcript(entries: SessionStreaming.entries(instructions: request.instructions, messages: Array(request.messages.dropLast())))
        )
        _ = try await SessionStreaming.run(session, prompt: request.messages.last?.text ?? "", options: Self.options(sampling, replyTokens: request.limits.replyTokens), emit: emit)
        return LocalTurnOutcome(finish: .complete)
    }

    func unload() async {
        let bridge = loaded.withLock { model in
            defer { model = nil }
            return model?.model
        }
        await bridge?.evict()
    }
}
#endif
