import Foundation

/// The engine family behind an on-device chat. A raw-value struct rather
/// than an enum, so a chat saved by a newer build with an engine this build
/// does not know still loads (and says the model is unavailable) instead of
/// failing to decode and disappearing.
nonisolated struct LocalBackend: RawRepresentable, Codable, Hashable, Sendable {
    let rawValue: String

    init(rawValue: String) { self.rawValue = rawValue }
    init(from decoder: Decoder) throws { rawValue = try decoder.singleValueContainer().decode(String.self) }
    func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        try container.encode(rawValue)
    }

    static let apple = LocalBackend(rawValue: "apple-system")
    static let mlx = LocalBackend(rawValue: "mlx")
    static let gguf = LocalBackend(rawValue: "gguf")

    var title: String {
        switch self {
        case .apple: "Apple"
        case .mlx: "MLX"
        case .gguf: "llama.cpp"
        default: rawValue
        }
    }
}

/// The exact on-device model a chat, reply or queued message is bound to.
/// Stored on the chat separately from its server profile: a chat with a
/// binding is local and is never sent to a server, whatever provider is
/// active and whether or not the model is still installed.
nonisolated struct LocalModelBinding: Codable, Hashable, Sendable {
    let backend: LocalBackend
    /// The catalog entry's stable ID, or `systemModelID` for Apple's model.
    let modelID: String
    /// The name shown while the catalog entry is not available.
    let displayName: String
    /// The pinned repository revision. Nil for Apple's model: iOS manages
    /// its version and does not report a file revision.
    let revision: String?
    /// SHA-256 of the weights file. Nil for Apple's model.
    let digest: String?

    static let systemModelID = "apple.system.default"
    static let appleSystem = LocalModelBinding(
        backend: .apple, modelID: systemModelID, displayName: "Apple Intelligence", revision: nil, digest: nil
    )

    /// The name is only a label: two bindings are the same model when the
    /// engine, ID, revision and digest match.
    static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.backend == rhs.backend && lhs.modelID == rhs.modelID && lhs.revision == rhs.revision && lhs.digest == rhs.digest
    }

    func hash(into hasher: inout Hasher) {
        hasher.combine(backend)
        hasher.combine(modelID)
        hasher.combine(revision)
        hasher.combine(digest)
    }
}

/// Where a queued message was meant to go when it was written.
nonisolated enum MobileTurnTarget: Equatable, Sendable {
    case server(id: UUID, type: MobileProviderType)
    case local(LocalModelBinding)
}

/// Why an on-device reply ended without being complete. A raw-value struct
/// for the same reason as `LocalBackend`.
nonisolated struct LocalReplyEnd: RawRepresentable, Codable, Hashable, Sendable {
    let rawValue: String

    init(rawValue: String) { self.rawValue = rawValue }
    init(from decoder: Decoder) throws { rawValue = try decoder.singleValueContainer().decode(String.self) }
    func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        try container.encode(rawValue)
    }

    static let stopped = LocalReplyEnd(rawValue: "stopped")
    static let background = LocalReplyEnd(rawValue: "background")
    static let heat = LocalReplyEnd(rawValue: "heat")
    static let memory = LocalReplyEnd(rawValue: "memory")
    static let relaunch = LocalReplyEnd(rawValue: "relaunch")
    static let failed = LocalReplyEnd(rawValue: "failed")
    static let empty = LocalReplyEnd(rawValue: "empty")
    /// Reached the reply limit. The text is usable, so unlike the others it
    /// stays in the conversation the model sees.
    static let limit = LocalReplyEnd(rawValue: "limit")
    /// A server ended the reply early. Like `limit`, the text stays.
    static let cutOff = LocalReplyEnd(rawValue: "cut_off")

    var isInterruption: Bool { self != .limit && self != .cutOff }

    var label: String {
        switch self {
        case .stopped: "Stopped before it finished."
        case .background: "Interrupted: the app left the foreground."
        case .heat: "Interrupted: the device is too warm."
        case .memory: "Interrupted: the device ran low on memory."
        case .relaunch: "Interrupted: the app closed before this reply finished."
        case .failed: "This reply failed."
        case .empty: "The model returned no text."
        case .limit: "Reached the on-device reply limit."
        case .cutOff: "Incomplete: this reply was cut off before its end."
        default: "This reply did not finish."
        }
    }
}

/// One role-tagged message of an on-device prompt.
nonisolated struct LocalPromptMessage: Equatable, Sendable {
    enum Role: String, Sendable { case system, user, assistant }
    let role: Role
    let text: String
}

/// Everything one on-device reply needs, captured when it starts.
nonisolated struct LocalTurnRequest: Sendable {
    let generationID: UUID
    let conversationID: UUID
    let binding: LocalModelBinding
    let instructions: String
    /// Completed earlier turns, then the current user message last.
    let messages: [LocalPromptMessage]
    var limits: LocalTurnLimits
}

nonisolated struct LocalTurnLimits: Equatable, Sendable {
    /// Prompt and reply together.
    var contextTokens: Int
    /// Reserved for the reply inside `contextTokens`.
    var replyTokens: Int
    var prefillBatch: Int
}

/// What an engine reports while it generates. The end of a reply is the
/// engine call returning or throwing, so there is exactly one.
nonisolated enum LocalEvent: Equatable, Sendable {
    case append(String)
    /// The whole reply so far, replacing what is shown.
    case replace(String)
    /// Older turns left out so the prompt fits the context window.
    case trimmed(turns: Int)
}

nonisolated struct LocalUsage: Equatable, Sendable {
    /// Counted by the engine's tokenizer; nil when it does not report one.
    var promptTokens: Int?
    var replyTokens: Int?
}

nonisolated struct LocalTurnOutcome: Equatable, Sendable {
    enum Finish: Sendable { case complete, limit }
    var finish: Finish
    var usage = LocalUsage()
}

/// Every way an on-device reply can fail, kept apart so the UI can say what
/// to do. Never contains prompt or reply text.
nonisolated enum LocalModelError: LocalizedError, Equatable {
    case busy
    case engineUnavailable(String)
    case notInstalled(String)
    case damaged(String)
    case locked
    case paused(LocalReplyEnd, String)
    case notEnoughMemory
    case inputTooLong
    case contextOverflow
    case unsupportedLanguage
    case refused
    case temporarilyUnavailable(String)
    case unsupportedContent(String)
    case incompatible(String)
    case generation(String)

    var errorDescription: String? {
        switch self {
        case .busy: "Another on-device reply is still finishing. Try again in a moment."
        case .engineUnavailable(let why): why
        case .notInstalled(let name): "\(name) is not installed on this device. Download it in Manage Models, or choose another model. Nothing was sent."
        case .damaged(let name): "\(name)'s files changed or are damaged. Delete and download it again in Manage Models."
        case .locked: "The model files are locked. Unlock the device and try again."
        case .paused(_, let why): why
        case .notEnoughMemory: "There is not enough free memory to load this model safely. Close other apps, or use a smaller model."
        case .inputTooLong: "This message is too long for the on-device model. Shorten it and send it again."
        case .contextOverflow: "This chat is too long for the on-device model. Start a new chat."
        case .unsupportedLanguage: "The on-device model does not support this language."
        case .refused: "The on-device model declined this request."
        case .temporarilyUnavailable(let why): why
        case .unsupportedContent(let why): why
        case .incompatible(let why): "This model cannot run in this version of the app: \(why)"
        case .generation(let why): "The on-device model stopped with an error: \(why)"
        }
    }
}

/// Fits a conversation into the context window by leaving out whole older
/// turns, never part of a message.
nonisolated enum LocalPromptBudget {
    struct Fitted: Equatable, Sendable {
        var messages: [LocalPromptMessage]
        var trimmedTurns: Int
        var promptTokens: Int
    }

    /// `count` returns the tokens of a full rendered prompt. The binary
    /// search keeps the number of tokenizations logarithmic in the turns.
    static func fit(
        _ messages: [LocalPromptMessage], limits: LocalTurnLimits,
        count: ([LocalPromptMessage]) async throws -> Int
    ) async throws -> Fitted {
        let budget = limits.contextTokens - limits.replyTokens
        let starts = messages.indices.filter { messages[$0].role == .user }
        guard let last = starts.last, last == messages.indices.last else { throw LocalModelError.incompatible("the prompt has no current message") }
        let all = try await count(messages)
        if all <= budget { return Fitted(messages: messages, trimmedTurns: 0, promptTokens: all) }
        // The fewest leading turns to drop, between 1 and all but the last.
        var low = 1
        var high = starts.count - 1
        var best: Fitted?
        while low <= high {
            try Task.checkCancellation()
            let middle = (low + high) / 2
            let candidate = Array(messages[starts[middle]...])
            let tokens = try await count(candidate)
            if tokens <= budget {
                best = Fitted(messages: candidate, trimmedTurns: middle, promptTokens: tokens)
                high = middle - 1
            } else {
                low = middle + 1
            }
        }
        guard let best else { throw LocalModelError.inputTooLong }
        return best
    }
}
