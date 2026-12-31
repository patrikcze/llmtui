import Foundation

enum MobileProviderType: String, Codable, CaseIterable, Identifiable {
    case ollama
    case lmStudio
    case openAICompatible

    var id: String { rawValue }

    var title: String {
        switch self {
        case .ollama: "Ollama"
        case .lmStudio: "LM Studio"
        case .openAICompatible: "OpenAI-compatible"
        }
    }

    var defaultBaseURL: String {
        switch self {
        case .ollama: "http://192.168.1.2:11434"
        case .lmStudio: "http://192.168.1.2:1234/v1"
        case .openAICompatible: "https://api.openai.com/v1"
        }
    }
}

struct MobileProviderProfile: Codable, Identifiable, Equatable, Sendable {
    var id: UUID
    var name: String
    var type: MobileProviderType
    var baseURL: String
    var model: String
    /// The model's context window in tokens, for the composer's context
    /// ring. Nil asks the server, falling back to 8192.
    var contextWindow: Int?

    init(
        id: UUID = UUID(),
        name: String = "Local provider",
        type: MobileProviderType = .ollama,
        baseURL: String = MobileProviderType.ollama.defaultBaseURL,
        model: String = "",
        contextWindow: Int? = nil
    ) {
        self.id = id
        self.name = name
        self.type = type
        self.baseURL = baseURL
        self.model = model
        self.contextWindow = contextWindow
    }
}

enum ChatRole: String, Codable, Sendable {
    case system
    case user
    case assistant
    case tool
}

struct MobileChatMessage: Codable, Identifiable, Equatable, Sendable {
    var id: UUID
    var role: ChatRole
    var text: String
    var createdAt: Date
    var isStreaming: Bool
    var attachments: [MobileAttachment]
    var toolActivities: [MobileToolActivity]
    /// Attachment passages ("documentID:chunkID") a document tool returned
    /// while this reply was generated; only these may be cited in it.
    var sourceRefs: [String]?
    /// The ∞ agent run behind this reply: plan, passes and checks.
    var agentRun: MobileAgentRun?
    /// The model's reasoning for this reply, kept apart from `text`: it is
    /// shown collapsed and never sent back to the model.
    var reasoning: String?
    /// The task graph behind this reply: its plan, node states and usage.
    /// Bounded metadata only; absent in every other reply.
    var taskGraph: MobileTaskGraphRecord?
    /// The on-device model that wrote this reply. Its images never load on
    /// their own, also after the chat moves to a server.
    var localModel: LocalModelBinding?
    /// Why a reply is incomplete; kept out of `text`, which may
    /// be sent back to a model.
    var localEnd: LocalReplyEnd?
    /// Older turns the on-device model did not see for this reply.
    var localTrimmedTurns: Int?

    init(
        id: UUID = UUID(),
        role: ChatRole,
        text: String,
        createdAt: Date = .now,
        isStreaming: Bool = false,
        attachments: [MobileAttachment] = [],
        toolActivities: [MobileToolActivity] = []
    ) {
        self.id = id
        self.role = role
        self.text = text
        self.createdAt = createdAt
        self.isStreaming = isStreaming
        self.attachments = attachments
        self.toolActivities = toolActivities
    }
}

enum MobileToolActivityStatus: String, Codable, Sendable {
    case waitingForApproval
    case running
    case completed
    case failed
    case rejected
}

struct MobileToolActivity: Codable, Identifiable, Equatable, Sendable {
    let id: UUID
    let name: String
    let detail: String
    var status: MobileToolActivityStatus
    var resultPreview: String?
    /// External MCP content follows the same remote-image trust boundary.
    var externalMCP: Bool?

    init(
        id: UUID = UUID(),
        name: String,
        detail: String,
        status: MobileToolActivityStatus,
        resultPreview: String? = nil,
        externalMCP: Bool? = nil
    ) {
        self.id = id
        self.name = name
        self.detail = detail
        self.status = status
        self.resultPreview = resultPreview
        self.externalMCP = externalMCP
    }
}

struct MobileAttachment: Codable, Identifiable, Equatable, Sendable {
    let id: UUID
    let data: Data
    let mediaType: String

    init(id: UUID = UUID(), data: Data, mediaType: String = "image/jpeg") {
        self.id = id
        self.data = data
        self.mediaType = mediaType
    }
}

/// The reasoning (brain) choice. `ReasoningCapability` resolves it for the
/// model and `ReasoningRequest` turns it into request fields; Automatic
/// sends nothing and keeps the model's and server's own default.
enum MobileReasoning: String, CaseIterable, Identifiable, Sendable {
    case automatic
    case off
    case on
    case low
    case medium
    case high

    var id: String { rawValue }

    var title: String {
        switch self {
        case .automatic: "Automatic"
        case .off: "Off"
        case .on: "On"
        case .low: "Low"
        case .medium: "Medium"
        case .high: "High"
        }
    }
}

/// When tools ask before running. Stored in Settings; `.always` is the default.
enum MobileToolApprovalMode: String, CaseIterable, Identifiable, Sendable {
    /// Web and memory tools ask every time.
    case always
    /// Web tools run without asking; saving or forgetting a memory still asks.
    case memoryChanges
    /// Nothing asks.
    case never

    static let storageKey = "iosToolApprovalMode"

    static var current: MobileToolApprovalMode {
        UserDefaults.standard.string(forKey: storageKey).flatMap(MobileToolApprovalMode.init(rawValue:)) ?? .always
    }

    var id: String { rawValue }

    var title: String {
        switch self {
        case .always: "Ask every time"
        case .memoryChanges: "Ask for memory changes"
        case .never: "Never ask"
        }
    }

    /// Whether running `tool` needs the user's approval in this mode. Tools
    /// that are always safe (`local_context`, `ask_user`) and reading memories
    /// never reach this check; once a reply has read attachment or MCP text,
    /// memories are only read after an approval, whatever the mode.
    func requiresApproval(_ tool: String) -> Bool {
        switch self {
        case .always: true
        case .memoryChanges: tool.hasPrefix("memory_")
        case .never: false
        }
    }
}

/// The chat choices one reply runs with, captured when it is sent or queued.
struct MobileTurnOptions: Equatable, Sendable {
    var toolsEnabled: Bool
    var reasoning: MobileReasoning
    var mcpServerIDs: [UUID] = []
    var mcpGenerations: [UUID: UUID] = [:]
    /// Run the ∞ agent loop for this message.
    var agentEnabled = false
    /// Chat, agent or task graph. `agentEnabled` stays for compatibility and
    /// is true exactly when this is `.agent`.
    var executionMode: MobileExecutionMode = .chat
}

/// Task graph requests only: the reply allowance sent as `max_tokens`, and
/// what is accepted from the stream whether or not the server honored it:
/// the bytes the model produced (answer, reasoning and tool calls) and the
/// number of streamed chunks, which bounds each chunk's repeated envelope.
nonisolated struct MobileRequestLimits: Equatable, Sendable {
    var maxTokens: Int
    var maxResponseBytes: Int
    var maxChunks: Int

    /// About 4 bytes a token covers almost all text; 8 leaves room for
    /// multi-byte scripts. A server sends at most one chunk a token plus a
    /// few for the role, finish reason and usage.
    init(replyTokens: Int) {
        maxTokens = replyTokens
        maxResponseBytes = replyTokens * 8 + 4_096
        maxChunks = replyTokens * 2 + 64
    }
}

/// A message typed while a reply is still generating. Sent automatically, in
/// order, once that reply finishes.
struct MobileQueuedMessage: Identifiable, Equatable {
    let id = UUID()
    /// The chat it was written in; it is sent there even if another chat is open.
    let conversationID: UUID
    let text: String
    let attachments: [MobileAttachment]
    let options: MobileTurnOptions
    /// The provider or on-device model it was written for. It is only sent
    /// there; if the chat moves meanwhile, it waits for the user.
    var target: MobileTurnTarget?
}

nonisolated struct ToolCall: Sendable, Equatable {
    let id: String
    let name: String
    let arguments: String
}

struct ChatTurnResult: Sendable {
    let text: String
    let toolCalls: [ToolCall]
    var reasoning = ""
    /// Token counts, when the server reported them (task graph requests ask).
    var usage: TokenUsage?
    /// The reply ended before the model was done, so the text may stop in the
    /// middle. A cut-off reply with tool calls is an error instead.
    var isCutOff = false
}

struct PendingToolApproval: Identifiable, Equatable {
    let id: UUID
    let name: String
    let summary: String
    var allowTitle = "Allow Once"
}

enum MobileChatError: LocalizedError {
    case invalidBaseURL
    case noProvider
    case noModel
    case invalidResponse
    case server(Int, String)
    case unsupportedTool(String)
    case unsafeURL
    case responseTooLarge
    case replyTooLong

    var errorDescription: String? {
        switch self {
        case .invalidBaseURL: "Enter a valid HTTP or HTTPS provider URL."
        case .noProvider: "Configure a provider before starting a chat."
        case .noModel: "Select or enter a model before starting a chat."
        case .invalidResponse: "The provider returned an unreadable response."
        case .server(let status, let detail): "Provider error \(status): \(detail)"
        case .unsupportedTool(let name): "The model requested unsupported tool “\(name)”."
        case .unsafeURL: "The web tool only accepts public HTTP or HTTPS URLs."
        case .responseTooLarge: "The web response exceeded the 1 MB safety limit."
        case .replyTooLong: "The model's reply exceeded the task graph's size limit."
        }
    }
}
