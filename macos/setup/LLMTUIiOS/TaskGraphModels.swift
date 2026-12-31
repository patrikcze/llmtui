import Foundation

// Task graphs (experimental, off by default): one task run as a small, fixed
// DAG of verified agent runs. The semantic reference is the terminal app's
// internal/taskgraph package and docs/task-graphs.md; this is an independent
// Swift implementation of the same contracts, not a port of its digests.
//
// Contracts kept from the reference:
// - A plan is untrusted input. It may name tools and dependencies; it cannot
//   grant a tool the app did not offer, add budget, approve itself or mark
//   anything done.
// - Only an outcome the app observed changes a node's state, and success
//   needs a verdict, a satisfied assessment for every mandatory criterion (a
//   conditional one may instead be not applicable) and every declared output.
// - The graph is fixed after validation: no back-edges, no expansion. A retry
//   is a state transition, not an edge, and only read nodes are retried.
//
// Everything in this file and in TaskGraphValidator / TaskGraphRun /
// TaskGraphAcceptance is pure and synchronous; MobileAppModel+TaskGraph does
// the networking through the one existing tool and approval path.

/// What a node may change. An empty or unknown effect is rejected, never
/// assumed to be read.
nonisolated enum TaskGraphEffect: String, Codable, Sendable, CaseIterable {
    case read
    case write
    case external
}

/// One artifact a node must produce. Only `text` is supported.
nonisolated struct TaskGraphOutput: Codable, Equatable, Sendable {
    var name: String
    var type: String
}

/// What an attempt may spend, or has spent.
nonisolated struct TaskGraphUsage: Codable, Equatable, Sendable {
    var modelRequests = 0
    var tokens = 0
    var toolCalls = 0

    static let zero = TaskGraphUsage()

    static func + (lhs: TaskGraphUsage, rhs: TaskGraphUsage) -> TaskGraphUsage {
        TaskGraphUsage(
            modelRequests: lhs.modelRequests + max(0, rhs.modelRequests),
            tokens: lhs.tokens + max(0, rhs.tokens),
            toolCalls: lhs.toolCalls + max(0, rhs.toolCalls)
        )
    }

    /// Whether any field of `self` is above the same field of `limit`.
    func exceeds(_ limit: TaskGraphUsage) -> Bool {
        modelRequests > limit.modelRequests || tokens > limit.tokens || toolCalls > limit.toolCalls
    }

    func remaining(after used: TaskGraphUsage) -> TaskGraphUsage {
        TaskGraphUsage(
            modelRequests: max(0, modelRequests - used.modelRequests),
            tokens: max(0, tokens - used.tokens),
            toolCalls: max(0, toolCalls - used.toolCalls)
        )
    }
}

/// One task of a plan. `dependsOn` names the nodes whose results it consumes.
nonisolated struct TaskGraphNode: Codable, Equatable, Sendable {
    var id: String
    var objective: String
    var dependsOn: [String] = []
    /// May fail without failing the graph; its dependants are still blocked.
    var optional = false
    var effect: TaskGraphEffect
    var tools: [String] = []
    /// Outputs of direct dependencies, as "node/artifact".
    var inputs: [String] = []
    var outputs: [TaskGraphOutput] = []
    var criteria: [String]
    /// 1-based numbers of the criteria that apply only when their stated
    /// condition holds; every other criterion is mandatory.
    var conditionalCriteria: [Int] = []
    var maxAttempts = 0
    var limits: TaskGraphUsage
    /// Seconds; nil means only the graph's deadline applies.
    var timeoutSeconds: Int?

    func isConditional(_ criterion: Int) -> Bool { conditionalCriteria.contains(criterion) }
}

/// A proposed or validated plan.
nonisolated struct TaskGraphSpec: Codable, Equatable, Sendable {
    static let schemaVersion = 1

    var version: Int
    var id: String
    var goal: String
    var nodes: [TaskGraphNode]
}

/// Bounds on a plan. Deliberately small: a local model's plan beyond them is
/// more likely wrong than useful.
nonisolated struct TaskGraphLimits: Equatable, Sendable {
    var bytes = 64 * 1_024
    var nodes = 16
    var edges = 48
    var depth = 8
    var criteria = 8
    var textBytes = 2_048
    var attempts = 3
    /// JSON nesting allowed in a plan; the schema needs 4.
    var jsonDepth = 8
}

/// The state of a node. A pending node whose dependencies all succeeded is
/// ready.
nonisolated enum TaskGraphNodeState: String, Codable, Sendable, CaseIterable {
    case pending
    case running
    case verifying
    case succeeded
    case failed
    case blocked
    case waitingForInput = "waiting_for_input"
    case cancelled
    case interrupted
    case budgetExhausted = "budget_exhausted"
    case verificationUnavailable = "verification_unavailable"

    var isTerminal: Bool {
        switch self {
        case .pending, .running, .verifying: false
        default: true
        }
    }

    var label: String {
        switch self {
        case .pending: "Pending"
        case .running: "Running"
        case .verifying: "Verifying"
        case .succeeded: "Verified"
        case .failed: "Failed"
        case .blocked: "Blocked"
        case .waitingForInput: "Needs input"
        case .cancelled: "Cancelled"
        case .interrupted: "Interrupted"
        case .budgetExhausted: "Out of budget"
        case .verificationUnavailable: "Not verified"
        }
    }
}

/// The verifier's verdict on one criterion.
nonisolated enum TaskGraphAssessmentStatus: String, Codable, Sendable, CaseIterable {
    case satisfied
    case failed
    case pending
    case notApplicable = "not_applicable"
}

/// One criterion's verdict; criteria are numbered from 1.
nonisolated struct TaskGraphAssessment: Codable, Equatable, Sendable {
    var criterion: Int
    var status: TaskGraphAssessmentStatus
    var note: String = ""
}

/// Why a node was not accepted, apart from the readable reason.
nonisolated enum TaskGraphFailureCode: String, Codable, Sendable {
    case mandatoryNotApplicable = "mandatory_criterion_not_applicable"
    case criterionUnmet = "criterion_unmet"
    case outputMissing = "output_missing"
    case emptyAnswer = "empty_answer"
    case incompleteAnswer = "incomplete_answer"
    case unverifiedCitation = "unverified_citation"
    case unauthorizedTool = "unauthorized_tool"
}

/// A bounded reference to what a node produced. Bodies are never stored
/// here: they stay in process memory and reach only declared consumers.
nonisolated struct TaskGraphArtifact: Codable, Equatable, Sendable {
    var name: String
    var type: String
    var producer: String
    var attempt: Int
    /// SHA-256 of the body, hex. Proves identity, never correctness.
    var digest: String
    var byteCount: Int
    var provenance: String
    var createdAt: Date
    /// Always true on iOS: the body lives only in memory, so a restart makes
    /// it unavailable and a consumer that still needs it reruns the producer
    /// (read) or blocks (write, external).
    var ephemeral = true

    var ref: String { "\(producer)/\(name)" }
}

/// The current view of a node.
nonisolated struct TaskGraphNodeStatus: Codable, Equatable, Sendable {
    var state: TaskGraphNodeState = .pending
    var reason = ""
    var attempts = 0
    var code: TaskGraphFailureCode?
    var assessments: [TaskGraphAssessment] = []
    var artifacts: [TaskGraphArtifact] = []
    var used: TaskGraphUsage = .zero
    /// Whether a tool of this node returned attachment or MCP text. A resume
    /// restores the approval taint from it.
    var readUntrustedContent = false
}

/// Text limits shared by the runtime and the views.
nonisolated enum TaskGraphText {
    /// One predecessor result in a consumer's brief.
    static let maxInputBytes = 4 * 1_024
    /// All predecessor results in one brief.
    static let maxInputsBytes = 12 * 1_024
    /// Reasons, notes and summaries kept in state or on disk.
    static let maxNoteBytes = 512

    /// `text` cut to at most `bytes` UTF-8 bytes at a character boundary.
    static func clip(_ text: String, bytes: Int) -> String {
        guard text.utf8.count > bytes else { return text }
        var result = ""
        var used = 0
        for character in text {
            let size = String(character).utf8.count
            if used + size > bytes { break }
            result.append(character)
            used += size
        }
        return result
    }

    /// Trimmed, control characters removed, likely secrets masked and cut to
    /// `bytes`. For text from a model or tool that is kept or shown.
    static func bounded(_ text: String, bytes: Int = maxNoteBytes) -> String {
        let cleaned = String(String.UnicodeScalarView(text.unicodeScalars.filter { scalar in
            scalar == "\n" || scalar == "\t" || !(scalar.properties.generalCategory == .control || scalar.properties.generalCategory == .format)
        })).trimmingCharacters(in: .whitespacesAndNewlines)
        return clip(TaskGraphSecrets.redact(cleaned), bytes: bytes)
    }
}

/// Masks strings that look like credentials before they are kept or shown.
nonisolated enum TaskGraphSecrets {
    private static let patterns: [NSRegularExpression] = [
        #"(?i)\bbearer\s+[A-Za-z0-9._~+/=-]{12,}"#,
        #"\bsk-[A-Za-z0-9_-]{16,}"#,
        #"\bgh[pousr]_[A-Za-z0-9]{20,}"#,
        #"\bAKIA[0-9A-Z]{16}\b"#,
        #"\bxox[abprs]-[A-Za-z0-9-]{10,}"#,
        #"(?i)\b(api[_-]?key|token|secret|password)\s*[:=]\s*\S{8,}"#,
        #"-----BEGIN [A-Z ]*PRIVATE KEY-----"#
    ].compactMap { try? NSRegularExpression(pattern: $0) }

    static func redact(_ text: String) -> String {
        var result = text
        for pattern in patterns {
            result = pattern.stringByReplacingMatches(
                in: result,
                range: NSRange(result.startIndex..., in: result),
                withTemplate: "[redacted]"
            )
        }
        return result
    }

    static func containsSecret(_ text: String) -> Bool { redact(text) != text }
}

/// The Task Graphs settings. Off by default, and every value is clamped to
/// an app-defined hard maximum, so neither a stored value nor a plan can go
/// past it.
nonisolated struct TaskGraphPolicy: Codable, Equatable, Sendable {
    static let enabledKey = "iosGraphEnabled"
    static let maxNodesKey = "iosGraphMaxNodes"
    static let maxRequestsKey = "iosGraphMaxRequests"
    static let maxTokensKey = "iosGraphMaxTokens"
    static let maxToolCallsKey = "iosGraphMaxToolCalls"
    static let maxMinutesKey = "iosGraphMaxMinutes"
    static let plannerTimeoutKey = "iosGraphPlannerTimeout"
    static let readAttemptsKey = "iosGraphReadAttempts"
    static let persistKey = "iosGraphPersist"

    static let nodeRange = 1...8
    static let requestRange = 4...96
    static let tokenRange = 16_000...400_000
    static let toolCallRange = 0...64
    static let minuteRange = 2...60
    static let plannerTimeoutRange = 30...300
    static let readAttemptRange = 1...3

    /// Reply allowances every request reserves before it is sent.
    static let answerReserve = 4_096
    static let verdictReserve = 1_024

    /// The verdict's reply allowance for a step with `criteria` criteria:
    /// each assessment carries a note, so a fixed allowance cut verbose but
    /// valid verdicts short. Never below `verdictReserve`.
    static func verdictReply(criteria: Int) -> Int {
        max(verdictReserve, 256 + max(0, criteria) * 192)
    }
    static let plannerReserve = 3_072
    /// Nodes run one at a time; parallel nodes are not supported.
    static let concurrentNodes = 1

    var enabled = false
    var maxNodes = 6
    var maxModelRequests = 32
    var maxTokens = 96_000
    var maxToolCalls = 24
    var maxMinutes = 15
    var plannerTimeoutSeconds = 120
    var maxReadAttempts = 2
    var persistCheckpoints = false

    var budget: TaskGraphUsage {
        TaskGraphUsage(modelRequests: maxModelRequests, tokens: maxTokens, toolCalls: maxToolCalls)
    }

    var maxDuration: TimeInterval { TimeInterval(maxMinutes * 60) }

    var limits: TaskGraphLimits {
        var limits = TaskGraphLimits()
        limits.nodes = maxNodes
        limits.attempts = maxReadAttempts
        return limits
    }

    /// Every value within its hard range.
    func clamped() -> TaskGraphPolicy {
        func clamp(_ value: Int, _ range: ClosedRange<Int>) -> Int { min(max(value, range.lowerBound), range.upperBound) }
        var policy = self
        policy.maxNodes = clamp(maxNodes, Self.nodeRange)
        policy.maxModelRequests = clamp(maxModelRequests, Self.requestRange)
        policy.maxTokens = clamp(maxTokens, Self.tokenRange)
        policy.maxToolCalls = clamp(maxToolCalls, Self.toolCallRange)
        policy.maxMinutes = clamp(maxMinutes, Self.minuteRange)
        policy.plannerTimeoutSeconds = clamp(plannerTimeoutSeconds, Self.plannerTimeoutRange)
        policy.maxReadAttempts = clamp(maxReadAttempts, Self.readAttemptRange)
        return policy
    }

    static func load(from defaults: UserDefaults = .standard) -> TaskGraphPolicy {
        var policy = TaskGraphPolicy()
        func read(_ key: String, into value: inout Int) {
            if defaults.object(forKey: key) != nil { value = defaults.integer(forKey: key) }
        }
        policy.enabled = defaults.bool(forKey: enabledKey)
        policy.persistCheckpoints = defaults.bool(forKey: persistKey)
        read(maxNodesKey, into: &policy.maxNodes)
        read(maxRequestsKey, into: &policy.maxModelRequests)
        read(maxTokensKey, into: &policy.maxTokens)
        read(maxToolCallsKey, into: &policy.maxToolCalls)
        read(maxMinutesKey, into: &policy.maxMinutes)
        read(plannerTimeoutKey, into: &policy.plannerTimeoutSeconds)
        read(readAttemptsKey, into: &policy.maxReadAttempts)
        return policy.clamped()
    }

    func save(to defaults: UserDefaults = .standard) {
        let policy = clamped()
        defaults.set(policy.enabled, forKey: Self.enabledKey)
        defaults.set(policy.persistCheckpoints, forKey: Self.persistKey)
        defaults.set(policy.maxNodes, forKey: Self.maxNodesKey)
        defaults.set(policy.maxModelRequests, forKey: Self.maxRequestsKey)
        defaults.set(policy.maxTokens, forKey: Self.maxTokensKey)
        defaults.set(policy.maxToolCalls, forKey: Self.maxToolCallsKey)
        defaults.set(policy.maxMinutes, forKey: Self.maxMinutesKey)
        defaults.set(policy.plannerTimeoutSeconds, forKey: Self.plannerTimeoutKey)
        defaults.set(policy.maxReadAttempts, forKey: Self.readAttemptsKey)
    }

    /// Restores every limit to its default and keeps the on/off choice.
    func restoringDefaults() -> TaskGraphPolicy {
        var policy = TaskGraphPolicy()
        policy.enabled = enabled
        return policy
    }
}

/// The three exclusive ways a message is handled.
nonisolated enum MobileExecutionMode: String, Codable, Sendable, CaseIterable {
    case chat
    case agent
    case graph
}
