import Foundation
#if canImport(FoundationModels)
import FoundationModels
#endif

/// Whether Apple's on-device model can answer now, and what to do if not.
nonisolated enum SystemModelAvailability: Equatable, Sendable {
    case ready
    /// Usable, but not in the device's language.
    case readyOtherLanguage
    case needsNewerOS
    case deviceNotEligible
    case notEnabled
    case preparing
    case unknown

    var isUsable: Bool { self == .ready || self == .readyOtherLanguage }

    var title: String {
        switch self {
        case .ready: "Ready"
        case .readyOtherLanguage: "Ready, but not in your device language"
        case .needsNewerOS: "Needs iOS 26 or later"
        case .deviceNotEligible: "Not supported on this device"
        case .notEnabled: "Apple Intelligence is off"
        case .preparing: "Model is being prepared"
        case .unknown: "Not available"
        }
    }

    var detail: String {
        switch self {
        case .ready: "Apple's model runs on this device. iOS downloads, updates and removes it."
        case .readyOtherLanguage: "Apple's model does not list your device language as supported. It may decline messages in that language."
        case .needsNewerOS: "Update iOS to use Apple's on-device model, or use a server."
        case .deviceNotEligible: "This device cannot run Apple Intelligence. Use a downloaded model or a server."
        case .notEnabled: "Turn on Apple Intelligence in the Settings app, then come back."
        case .preparing: "iOS is still downloading or preparing the model. Try again later, on Wi-Fi and power."
        case .unknown: "iOS did not give a reason. Try again later, or choose another model."
        }
    }

    static func current() -> SystemModelAvailability {
        #if canImport(FoundationModels)
        guard #available(iOS 26.0, *) else { return .needsNewerOS }
        let model = SystemLanguageModel.default
        switch model.availability {
        case .available: return model.supportsLocale() ? .ready : .readyOtherLanguage
        case .unavailable(.deviceNotEligible): return .deviceNotEligible
        case .unavailable(.appleIntelligenceNotEnabled): return .notEnabled
        case .unavailable(.modelNotReady): return .preparing
        case .unavailable: return .unknown
        }
        #else
        return .needsNewerOS
        #endif
    }

    /// The model's real context size, or nil when it cannot be asked.
    static func usableContextSize(_ reported: Int) -> Int? { reported > 0 ? reported : nil }

    /// Nil when unknown. The framework can call the model available and
    /// still report 0 (seen in the iOS 27 Simulator).
    static func contextSize() -> Int? {
        #if canImport(FoundationModels)
        guard #available(iOS 26.0, *), SystemLanguageModel.default.isAvailable else { return nil }
        return usableContextSize(SystemLanguageModel.default.contextSize)
        #else
        return nil
        #endif
    }
}

#if canImport(FoundationModels)
/// Apple's on-device system model through the public session API. Only
/// `SystemLanguageModel.default` is ever used: never Private Cloud Compute.
/// A session is built from the saved transcript for each reply and then
/// dropped, so history has one owner and chats cannot share state.
@available(iOS 26.0, *)
nonisolated final class SystemLanguageEngine: LocalEngine {
    func load(_ model: LocalEngineModel) async throws {}
    func unload() async {}

    func generate(
        _ request: LocalTurnRequest, gate: LocalComputeGate,
        emit: @escaping @Sendable (LocalEvent) async -> Void
    ) async throws -> LocalTurnOutcome {
        let availability = SystemModelAvailability.current()
        guard availability.isUsable else { throw LocalModelError.temporarilyUnavailable("\(availability.title). \(availability.detail)") }
        let model = SystemLanguageModel.default
        var limits = request.limits
        limits.contextTokens = SystemModelAvailability.contextSize() ?? LocalResourcePolicy.contextTokens
        limits.replyTokens = min(limits.replyTokens, limits.contextTokens / 4)
        let fitted: LocalPromptBudget.Fitted
        do {
            fitted = try await LocalPromptBudget.fit(request.messages, limits: limits) { messages in
                try await Self.count(SessionStreaming.entries(instructions: request.instructions, messages: messages), model: model)
            }
        } catch { throw SessionStreaming.mapped(error) }
        if fitted.trimmedTurns > 0 { await emit(.trimmed(turns: fitted.trimmedTurns)) }
        try await gate.pass()
        let session = LanguageModelSession(
            model: model,
            transcript: Transcript(entries: SessionStreaming.entries(instructions: request.instructions, messages: Array(fitted.messages.dropLast())))
        )
        let text = try await SessionStreaming.run(session, prompt: fitted.messages.last?.text ?? "", options: GenerationOptions(maximumResponseTokens: limits.replyTokens), emit: emit)
        // The session API does not say why a reply ended, so a reply that
        // used its whole allowance is reported as reaching the limit.
        let replyTokens = await Self.countedReply(text, model: model)
        return LocalTurnOutcome(
            finish: (replyTokens ?? 0) >= limits.replyTokens ? .limit : .complete,
            usage: LocalUsage(promptTokens: Self.countsTokens ? fitted.promptTokens : nil, replyTokens: replyTokens)
        )
    }

    private static var countsTokens: Bool {
        if #available(iOS 26.4, *) { true } else { false }
    }

    private static func count(_ entries: [Transcript.Entry], model: SystemLanguageModel) async throws -> Int {
        if #available(iOS 26.4, *) { return try await model.tokenCount(for: entries) }
        // No counter before iOS 26.4: two characters a token is well above
        // the real count for European languages, so it trims early instead
        // of overflowing.
        return entries.reduce(0) { $0 + SessionStreaming.text(of: $1).utf8.count / 2 + 8 }
    }

    private static func countedReply(_ text: String, model: SystemLanguageModel) async -> Int? {
        guard #available(iOS 26.4, *) else { return nil }
        return try? await model.tokenCount(for: text)
    }
}

/// Session plumbing shared by Apple's model and the opt-in MLX bridge.
@available(iOS 26.0, *)
nonisolated enum SessionStreaming {
    static func entries(instructions: String, messages: [LocalPromptMessage]) -> [Transcript.Entry] {
        var entries: [Transcript.Entry] = []
        if !instructions.isEmpty {
            entries.append(.instructions(.init(segments: [.text(.init(content: instructions))], toolDefinitions: [])))
        }
        for message in messages {
            let segments: [Transcript.Segment] = [.text(.init(content: message.text))]
            switch message.role {
            case .user: entries.append(.prompt(.init(segments: segments)))
            case .assistant: entries.append(.response(.init(assetIDs: [], segments: segments)))
            // Only the app's own instructions may instruct the model.
            case .system: break
            }
        }
        return entries
    }

    static func text(of entry: Transcript.Entry) -> String {
        let segments: [Transcript.Segment] = switch entry {
        case .instructions(let value): value.segments
        case .prompt(let value): value.segments
        case .response(let value): value.segments
        default: []
        }
        return segments.map { if case .text(let text) = $0 { text.content } else { "" } }.joined()
    }

    /// Streams one reply. Snapshots are cumulative, so each is reported as
    /// the whole text and never appended.
    static func run(
        _ session: LanguageModelSession, prompt: String, options: GenerationOptions,
        emit: @Sendable (LocalEvent) async -> Void
    ) async throws -> String {
        var last = ""
        do {
            for try await snapshot in session.streamResponse(to: Prompt(prompt), options: options) {
                try Task.checkCancellation()
                guard snapshot.content != last else { continue }
                last = snapshot.content
                await emit(.replace(last))
            }
            try Task.checkCancellation()
            return last
        } catch {
            let cancelled = Task.isCancelled
            await drain(session)
            if cancelled { throw CancellationError() }
            throw mapped(error)
        }
    }

    /// Waits until the framework reports the session idle, for at most five
    /// seconds: the wait must outlive the cancelled task that asks for it.
    private static func drain(_ session: LanguageModelSession) async {
        await Task.detached {
            for _ in 0..<250 where session.isResponding { try? await Task.sleep(for: .milliseconds(20)) }
        }.value
    }

    static func mapped(_ error: any Error) -> any Error {
        if error is CancellationError || error is LocalModelError { return error }
        #if compiler(>=6.4)
        if #available(iOS 27.0, *), let error = error as? LanguageModelError {
            switch error {
            case .contextSizeExceeded: return LocalModelError.contextOverflow
            case .unsupportedLanguageOrLocale: return LocalModelError.unsupportedLanguage
            case .refusal, .guardrailViolation: return LocalModelError.refused
            case .rateLimited, .timeout: return LocalModelError.temporarilyUnavailable("The on-device model is busy. Try again in a moment.")
            default: return LocalModelError.generation("the request is not supported")
            }
        }
        #endif
        if let error = error as? LanguageModelSession.GenerationError {
            switch error {
            case .exceededContextWindowSize: return LocalModelError.contextOverflow
            case .unsupportedLanguageOrLocale: return LocalModelError.unsupportedLanguage
            case .refusal, .guardrailViolation: return LocalModelError.refused
            case .assetsUnavailable: return LocalModelError.temporarilyUnavailable("Apple's model is not ready. Try again later.")
            case .rateLimited, .concurrentRequests: return LocalModelError.temporarilyUnavailable("The on-device model is busy. Try again in a moment.")
            default: return LocalModelError.generation("the request is not supported")
            }
        }
        // The type only: a framework message could quote the conversation.
        return LocalModelError.generation(String(describing: type(of: error)))
    }
}
#endif
