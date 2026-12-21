import Foundation

/// Why a graph request or tool batch was not admitted.
nonisolated struct TaskGraphBudgetError: LocalizedError, Equatable, Sendable {
    let message: String
    init(_ message: String) { self.message = message }
    var errorDescription: String? { message }
}

/// Live accounting of one node attempt (or of planning). Every model request
/// is admitted here before it is sent, with its full reply allowance
/// reserved, and every tool batch before any call in it runs.
nonisolated struct TaskGraphMeter: Equatable, Sendable {
    /// What the attempt may spend in all.
    let limits: TaskGraphUsage
    let deadline: Date?
    /// The selected model's context window; a request must fit in it.
    let contextWindow: Int
    private(set) var used: TaskGraphUsage = .zero
    /// Whether some request's usage was estimated (the server reported none).
    private(set) var estimated = false
    /// Tokens reserved by the request in flight, released when it settles.
    private var pendingReservation = 0

    init(limits: TaskGraphUsage, deadline: Date?, contextWindow: Int) {
        self.limits = limits
        self.deadline = deadline
        self.contextWindow = contextWindow
    }

    /// Admits one request of about `promptTokens` with up to `reply` tokens
    /// of answer, and charges it in full until it settles.
    mutating func admit(promptTokens: Int, reply: Int, now: Date) throws {
        if let deadline, now >= deadline { throw TaskGraphBudgetError("The task graph's time limit was reached.") }
        guard used.modelRequests + 1 <= limits.modelRequests else {
            throw TaskGraphBudgetError("The step used all \(limits.modelRequests) of its model requests.")
        }
        guard used.tokens + promptTokens + reply <= limits.tokens else {
            throw TaskGraphBudgetError("The next request (about \(promptTokens) tokens plus a \(reply)-token reply) does not fit the step's remaining \(max(0, limits.tokens - used.tokens)) tokens.")
        }
        guard promptTokens + reply <= contextWindow else {
            throw TaskGraphBudgetError("The next request (about \(promptTokens + reply) tokens) does not fit the model's \(contextWindow)-token context window.")
        }
        used.modelRequests += 1
        used.tokens += promptTokens + reply
        pendingReservation = promptTokens + reply
    }

    /// Replaces the in-flight reservation with what the request spent: the
    /// server's count when it reported one, else an estimate (marked).
    mutating func settle(promptTokens: Int, reported: TokenUsage?, completionCharacters: Int) {
        used.tokens -= pendingReservation
        pendingReservation = 0
        if let reported, reported.total > 0 {
            used.tokens += reported.total
        } else {
            estimated = true
            used.tokens += promptTokens + TokenEstimate.tokens(characters: completionCharacters)
        }
    }

    /// Admits a batch of `count` tool calls, or none of it.
    mutating func admitTools(_ count: Int, now: Date) throws {
        if let deadline, now >= deadline { throw TaskGraphBudgetError("The task graph's time limit was reached.") }
        guard used.toolCalls + count <= limits.toolCalls else {
            throw TaskGraphBudgetError("This batch of \(count) tool calls would exceed the step's limit of \(limits.toolCalls); none of them ran.")
        }
        used.toolCalls += count
    }
}

/// Token counts a server reported for one request.
nonisolated struct TokenUsage: Equatable, Sendable {
    var prompt: Int
    var completion: Int
    var total: Int { prompt + completion }
}

/// The documented conservative estimate used when a server reports no
/// usage: one token per 3 characters (local tokenizers average closer to
/// 4, so this over-counts), plus a small per-message overhead.
nonisolated enum TokenEstimate {
    static func tokens(characters: Int) -> Int { (characters + 2) / 3 }

    /// A request's prompt: its messages and tool definitions as sent.
    static func prompt(messages: [[String: Any]], tools: [[String: Any]]?) -> Int {
        let messageBytes = (try? JSONSerialization.data(withJSONObject: messages))?.count ?? 0
        let toolBytes = tools.flatMap { try? JSONSerialization.data(withJSONObject: $0) }?.count ?? 0
        return tokens(characters: messageBytes + toolBytes) + messages.count * 4
    }
}

/// Turns a planner's graph into one the app will run: each node gets an
/// even share of what is left of the graph budget (the planner's own limits
/// are never used), attempts and timeouts are capped by the settings, and a
/// plan whose nodes could not answer and be verified is refused.
nonisolated enum TaskGraphBounds {
    static func bound(_ graph: TaskGraph, policy: TaskGraphPolicy, plannerUsed: TaskGraphUsage, contextWindow: Int) throws -> TaskGraph {
        let policy = policy.clamped()
        guard contextWindow >= TaskGraphPolicy.answerReserve + TaskGraphPolicy.verdictReserve + 1_024 else {
            throw TaskGraphError("the model's \(contextWindow)-token context window is too small for verified steps; set a larger context window for this provider")
        }
        let remaining = policy.budget.remaining(after: plannerUsed)
        let count = max(1, graph.nodes.count)
        let share = TaskGraphUsage(
            modelRequests: remaining.modelRequests / count,
            tokens: remaining.tokens / count,
            toolCalls: remaining.toolCalls / count
        )
        var spec = graph.spec
        for index in spec.nodes.indices {
            let node = spec.nodes[index]
            // An answer and its verdict, plus a continuation with tools.
            let need = node.tools.isEmpty ? 2 : 3
            guard share.modelRequests >= need, !(node.tools.count > 0 && share.toolCalls < 1) else {
                throw TaskGraphError("the graph budget is too small for \(count) steps; raise the request or tool-call limit in Settings › Task Graphs, or ask for a smaller task")
            }
            let verdict = TaskGraphPolicy.verdictReply(criteria: node.criteria.count)
            guard contextWindow >= TaskGraphPolicy.answerReserve + verdict + 1_024 else {
                throw TaskGraphError("step \"\(node.id)\" has \(node.criteria.count) criteria, too many to verify in the model's \(contextWindow)-token context window; set a larger context window or ask for a smaller task")
            }
            let floor = (need - 1) * TaskGraphPolicy.answerReserve + verdict
            guard share.tokens >= floor else {
                throw TaskGraphError("each of the \(count) steps would get \(share.tokens) tokens, but step \"\(node.id)\" needs at least \(floor) before prompts; raise the token limit in Settings › Task Graphs")
            }
            spec.nodes[index].limits = share
            spec.nodes[index].maxAttempts = node.effect == .read ? min(max(node.maxAttempts, 1), policy.maxReadAttempts) : 1
            if let timeout = node.timeoutSeconds {
                spec.nodes[index].timeoutSeconds = min(timeout, policy.maxMinutes * 60)
            }
        }
        return try TaskGraph(spec, limits: policy.limits)
    }
}

/// Which built-in tools a graph may use, and what each can change. Unknown
/// tools are unavailable; `ask_user` is never offered to a node.
nonisolated enum TaskGraphTools {
    static func effect(of name: String) -> TaskGraphEffect? {
        switch name {
        case "local_context", "document_list", "document_search", "document_read", "memory_list", "memory_search": .read
        case "memory_remember", "memory_forget": .write
        case "web_search", "web_fetch", "web_research": .external
        case let mcp where mcp.hasPrefix("mcp_"): .external
        default: nil
        }
    }

    /// Tools whose results are text the user did not write (attachments,
    /// MCP); reading one keeps later outbound tools asking first.
    static func readsUntrustedContent(_ name: String) -> Bool {
        name == "document_search" || name == "document_read" || name.hasPrefix("mcp_")
    }

    /// A one-line description for the planner. MCP descriptions are
    /// untrusted, so MCP tools are offered by name only.
    static func summary(of definition: [String: Any]) -> (name: String, summary: String?)? {
        guard let function = definition["function"] as? [String: Any], let name = function["name"] as? String else { return nil }
        guard !name.hasPrefix("mcp_") else { return (name, nil) }
        let description = (function["description"] as? String) ?? ""
        let first = description.split(separator: ".", maxSplits: 1).first.map(String.init) ?? description
        return (name, TaskGraphText.bounded(first, bytes: 200))
    }
}
