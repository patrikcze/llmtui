import Foundation

// Task graph orchestration (experimental, off by default). The graph only
// decides which verified step runs next; every model request goes through
// `streamModel`, every tool call through `runRounds` → `execute`, with the
// same approvals, consent and MCP checks as chat and agent mode. There is no
// second tool path and no second approval controller.
//
// 1. Planning: one tool-free request (and at most one repair) with no chat
//    history and no memories. The plan is validated, bounded and shown for
//    review; nothing runs.
// 2. Approval: binds the plan's digest and the chat's environment (provider,
//    tools, attachments, MCP generations, settings). Approving the plan
//    approves no tool call.
// 3. Execution: one generation task runs every step in order. A step sees
//    only its brief and its declared inputs, is offered only its own tools,
//    and is checked by a separate tool-free verifier request. Attachment and
//    MCP taint carries across steps, so outbound tools keep asking.

/// Why the running graph was stopped.
enum TaskGraphStopKind: Equatable, Sendable {
    /// Stop, cancel, delete or archive: final, not resumable.
    case user
    /// The app's lifecycle (screen lock with MCP tools): resumable after a
    /// fresh approval.
    case lifecycle
}

/// A plan waiting for the user's approval.
struct TaskGraphReview: Equatable {
    let graph: TaskGraph
    let conversationID: UUID
    let messageID: UUID
    let profileID: UUID
    let options: MobileTurnOptions
    let plannerUsed: TaskGraphUsage
    /// The environment the plan was reviewed under; approval recomputes it.
    let environment: String
    /// Set when this review resumes a saved or interrupted run.
    let checkpoint: TaskGraphCheckpoint?
    let contactsExternal: Bool
    let mayChange: Bool

    var digest: String { graph.digest }
    var shortDigest: String { String(graph.digest.prefix(12)) }
}

/// The node a `runRounds` call works for: its id and the only tools it may
/// call.
struct TaskGraphNodeScope: Equatable, Sendable {
    let nodeID: String
    let allowed: Set<String>
}

/// Observed graph state.
struct TaskGraphState {
    /// The Task Graphs settings, read once and updated through
    /// `updateGraphPolicy`.
    var policy = MobileAppModel.isTesting ? TaskGraphPolicy() : TaskGraphPolicy.load()
    var review: TaskGraphReview?
    var run: TaskGraphRun?
    /// The chat and message of the graph being planned or run.
    var conversationID: UUID?
    var messageID: UUID?
    var isPlanning = false
    var stopKind: TaskGraphStopKind?
    /// A one-line result of a /graph command, shown above the composer.
    var notice: String?
    /// Interrupted runs, per chat, for a resume in this process.
    var interrupted: [UUID: TaskGraphCheckpoint] = [:]
    // The active node's observations, filled only by tools, never by text.
    var nodeSourceRefs: Set<String> = []
    var nodeReadUntrusted = false
    var nodeNeedsInput: String?
}

/// Graph state that views do not observe.
struct TaskGraphControl {
    var meter: TaskGraphMeter?
    var deadlineExpired = false
    var usageEstimated = false
    /// Step results, by "graphID|node/output": process memory only, given
    /// only to declared consumers.
    var bodies: [String: String] = [:]
    /// Each step's full answer, for the final result.
    var answers: [String: String] = [:]
    var revision = 0
    var createdAt = Date()
    var startedAt = Date()
    var elapsedBefore: TimeInterval = 0
    /// Batches refused for naming a tool outside the step's authority.
    var refusedBatches = 0
}

/// A /graph command from the composer.
enum TaskGraphCommand: Equatable {
    case status, on, off, cancel
    case plan(String)
    case approve(String)
    case resume(String?)
    case invalid(String)

    static let usage = "Usage: /graph [status|on|off|plan <task>|approve <digest>|cancel|resume [id]]"

    /// Nil unless `text` is a /graph command.
    init?(_ text: String) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed == "/graph" || trimmed.hasPrefix("/graph ") || trimmed.hasPrefix("/graph\n") else { return nil }
        let rest = trimmed.dropFirst("/graph".count).trimmingCharacters(in: .whitespacesAndNewlines)
        let parts = rest.split(maxSplits: 1, whereSeparator: \.isWhitespace).map(String.init)
        let argument = parts.count > 1 ? parts[1].trimmingCharacters(in: .whitespacesAndNewlines) : ""
        switch parts.first ?? "" {
        case "", "status": self = .status
        case "on": self = .on
        case "off": self = .off
        case "cancel": self = .cancel
        case "plan": self = argument.isEmpty ? .invalid(Self.usage) : .plan(argument)
        case "approve": self = .approve(argument)
        case "resume": self = .resume(argument.isEmpty ? nil : argument)
        default: self = .invalid(Self.usage)
        }
    }
}

/// A message about a graph for the user, not a crash.
struct TaskGraphNotice: LocalizedError {
    let message: String
    init(_ message: String) { self.message = message }
    var errorDescription: String? { message }
}

extension MobileAppModel {
    // MARK: - Mode and settings

    /// How the next message is handled. Graph mode needs Task Graphs on.
    var executionMode: MobileExecutionMode {
        if graphSelected && graph.policy.enabled { return .graph }
        return agentEnabled ? .agent : .chat
    }

    func setExecutionMode(_ mode: MobileExecutionMode) {
        switch mode {
        case .chat:
            agentEnabled = false
            graphSelected = false
        case .agent:
            agentEnabled = true
        case .graph:
            guard graph.policy.enabled else { return }
            graphSelected = true
        }
    }

    /// Whether a graph is being planned or run.
    var graphIsActive: Bool {
        isGenerating && (graph.isPlanning || graph.run != nil)
    }

    /// Saves new Task Graphs settings. Turning them off is refused while a
    /// graph runs; once off, no new graph can be planned or approved.
    @discardableResult
    func updateGraphPolicy(_ policy: TaskGraphPolicy) -> Bool {
        let policy = policy.clamped()
        if !policy.enabled, graphIsActive {
            errorMessage = "A task graph is running. Cancel it before turning Task Graphs off."
            return false
        }
        graph.policy = policy
        policy.save(to: graphDefaults)
        if !policy.enabled {
            graphSelected = false
            if graph.review != nil { discardGraphReview(reason: "Task Graphs were turned off; nothing ran.") }
        }
        return true
    }

    // MARK: - Commands (buttons call the same operations)

    func runGraphCommand(_ command: TaskGraphCommand) {
        graph.notice = nil
        switch command {
        case .status:
            graph.notice = graphStatusLine()
        case .on:
            var policy = graph.policy
            policy.enabled = true
            if updateGraphPolicy(policy) {
                graphSelected = true
                graph.notice = "Task Graphs on. Describe a task: a plan is proposed for review and nothing runs until you approve it."
            }
        case .off:
            var policy = graph.policy
            policy.enabled = false
            if updateGraphPolicy(policy) { graph.notice = "Task Graphs off." }
        case .plan(let task):
            guard graph.policy.enabled else { errorMessage = "Task Graphs are off. Turn them on in Settings › Task Graphs or with /graph on."; return }
            sendGraphTask(task)
        case .approve(let digest):
            approveGraph(digest: digest)
        case .cancel:
            cancelGraph()
        case .resume(let id):
            resumeGraph(id: id)
        case .invalid(let usage):
            errorMessage = usage
        }
    }

    private func graphStatusLine() -> String {
        var line = "Task Graphs \(graph.policy.enabled ? "on" : "off")"
        if let review = graph.review {
            line += " · plan \(review.shortDigest) waits for approval (\(review.graph.nodes.count) steps)"
        } else if graph.isPlanning {
            line += " · planning"
        } else if let run = graph.run {
            line += " · running · \(run.summary.succeeded.count) of \(run.graph.order.count) steps verified"
        } else if let id = currentConversationID, graph.interrupted[id] != nil {
            line += " · an interrupted graph can be resumed"
        }
        return line
    }

    /// Sends `task` as a graph turn, queued like any message while a reply
    /// is generating.
    private func sendGraphTask(_ task: String) {
        guard currentLocalBinding == nil else { errorMessage = LocalCapabilities.graphUnavailable; return }
        let options = MobileTurnOptions(
            toolsEnabled: toolsEnabled, reasoning: reasoning, mcpServerIDs: selectedMCPServerIDs,
            mcpGenerations: mcp.connections.mapValues(\.generation), agentEnabled: false, executionMode: .graph
        )
        let conversationID = currentConversationID ?? newConversation()
        if isGenerating || graph.review != nil {
            queuedMessages.append(MobileQueuedMessage(conversationID: conversationID, text: task, attachments: [], options: options, target: target(of: conversationID)))
            return
        }
        dispatch(text: task, attachments: [], options: options, conversationID: conversationID)
    }

    // MARK: - Budget hooks used by streamModel and runRounds

    /// Admits one graph request against the active meter and returns its
    /// prompt estimate. Called before every send, a resend included.
    func admitGraphRequest(messages: [[String: Any]], tools: [[String: Any]]?, reply: Int) throws -> Int {
        guard var meter = graphControl.meter else {
            throw TaskGraphBudgetError("A task graph request was made outside a step.")
        }
        let prompt = TokenEstimate.prompt(messages: messages, tools: tools)
        try meter.admit(promptTokens: prompt, reply: reply, now: .now)
        graphControl.meter = meter
        return prompt
    }

    func settleGraphRequest(prompt: Int, result: ChatTurnResult) {
        guard var meter = graphControl.meter else { return }
        let characters = result.text.count + result.reasoning.count + result.toolCalls.reduce(0) { $0 + $1.name.count + $1.arguments.count }
        meter.settle(promptTokens: prompt, reported: result.usage, completionCharacters: characters)
        graphControl.meter = meter
        graphControl.usageEstimated = graphControl.usageEstimated || meter.estimated
    }

    /// Checks a node's whole tool batch before any call in it runs. Returns
    /// the refusal sent back for every call, or nil to run the batch.
    func graphBatchRefusal(_ calls: [ToolCall], node: TaskGraphNodeScope, assistantID: UUID) -> String? {
        if let ask = calls.first(where: { $0.name == "ask_user" }) {
            let question = (try? JSONSerialization.jsonObject(with: Data(ask.arguments.utf8)) as? [String: Any])
                .flatMap { ToolArguments.string($0, ["question", "text", "prompt", "message"]) } ?? "The step asked for more information."
            graph.nodeNeedsInput = TaskGraphText.bounded(question, bytes: 300)
            let activity = appendToolActivity(to: assistantID, name: "ask_user", detail: "Step \(node.nodeID) needs input", status: .rejected)
            updateToolActivity(activity, in: assistantID, status: .rejected, result: graph.nodeNeedsInput)
            return "Error: a task graph step cannot ask the user; it ends as waiting for input. No calls in this batch were executed."
        }
        if let outside = calls.first(where: { !node.allowed.contains($0.name) }) {
            graphControl.refusedBatches += 1
            let name = TaskGraphText.bounded(outside.name, bytes: 80)
            let activity = appendToolActivity(to: assistantID, name: name, detail: "Refused: not a tool of step \(node.nodeID)", status: .failed)
            let list = node.allowed.isEmpty ? "this step has no tools: reply with its result" : "this step may use only " + node.allowed.sorted().joined(separator: ", ")
            let refusal = "Error: tool \"\(name)\" is not available to this step; \(list), and other steps of the plan handle the rest. No calls in this batch were executed."
            updateToolActivity(activity, in: assistantID, status: .failed, result: refusal)
            return refusal
        }
        do {
            guard var meter = graphControl.meter else { return "Error: no step is running. No calls in this batch were executed." }
            try meter.admitTools(calls.count, now: .now)
            graphControl.meter = meter
        } catch {
            return "Error: \(error.localizedDescription)"
        }
        return nil
    }

    // MARK: - Planning

    /// The graph's tools: what this turn offers, minus anything without a
    /// known effect (`ask_user`, unknown names).
    private func graphCatalog(options: MobileTurnOptions, conversationID: UUID) throws -> (tools: [[String: Any]], allowed: Set<String>, readOnly: Set<String>, summaries: [String: String], bindings: [String: MobileMCPBinding], attachments: [ChatDocument]) {
        let catalog = try toolCatalog(options: options, conversationID: conversationID)
        var allowed = Set<String>()
        var readOnly = Set<String>()
        var summaries: [String: String] = [:]
        for definition in catalog.tools {
            guard let (name, summary) = TaskGraphTools.summary(of: definition), let effect = TaskGraphTools.effect(of: name) else { continue }
            allowed.insert(name)
            if effect == .read { readOnly.insert(name) }
            if let summary { summaries[name] = summary }
        }
        let tools = catalog.tools.filter { definition in
            ((definition["function"] as? [String: Any])?["name"] as? String).map(allowed.contains) ?? false
        }
        return (tools, allowed, readOnly, summaries, catalog.bindings, catalog.attachments)
    }

    /// The model's context window for `profile`.
    func contextWindow(for profile: MobileProviderProfile) -> Int {
        if let configured = profile.contextWindow, configured > 0 { return configured }
        return detectedContextWindows[contextKey(profile)] ?? ContextUsageEstimate.fallbackWindow
    }

    /// Everything a plan approval depends on, hashed. Credentials are never
    /// part of it.
    func graphEnvironment(conversationID: UUID, profile: MobileProviderProfile, options: MobileTurnOptions) throws -> String {
        let catalog = try graphCatalog(options: options, conversationID: conversationID)
        let consent = conversations.first { $0.id == conversationID }?.documentConsentProfileIDs?.contains(profile.id) == true
        let policy = graph.policy
        var parts = [
            "conversation=\(conversationID.uuidString)",
            "provider=\(profile.id.uuidString)|\(profile.type.rawValue)|\(profile.baseURL)|\(profile.model)|\(profile.contextWindow ?? 0)",
            "tools=\(options.toolsEnabled)|memory=\(MobileMemoryStore.isEnabled)|approval=\(MobileToolApprovalMode.current.rawValue)|consent=\(consent)",
            "policy=\(policy.maxNodes)|\(policy.maxModelRequests)|\(policy.maxTokens)|\(policy.maxToolCalls)|\(policy.maxMinutes)|\(policy.maxReadAttempts)|\(policy.persistCheckpoints)"
        ]
        parts += catalog.allowed.sorted().map { "tool=\($0)|\(TaskGraphTools.effect(of: $0)?.rawValue ?? "")" }
        parts += catalog.bindings.values.sorted { $0.providerName < $1.providerName }.map { "mcp=\($0.providerName)|\($0.serverID.uuidString)|\($0.generation.uuidString)" }
        parts += Self.attachmentFingerprint(catalog.attachments)
        return TaskGraphCanonical.sha256(parts.joined(separator: "\n"))
    }

    private static func attachmentFingerprint(_ documents: [ChatDocument]) -> [String] {
        documents.sorted { $0.id < $1.id }.map { "doc=\($0.id)|\($0.byteCount)|\($0.status.label)|\($0.importedAt.timeIntervalSince1970)" }
    }

    /// Provider identity and attachments, kept with a checkpoint: a resume
    /// under another provider or model, or changed attachments, is refused,
    /// because finished steps rest on them.
    private func resumeFingerprint(conversationID: UUID, profile: MobileProviderProfile) -> String {
        let parts = ["\(profile.id.uuidString)|\(profile.baseURL)|\(profile.model)"]
            + Self.attachmentFingerprint(documents.documents(in: conversationID))
        return TaskGraphCanonical.sha256(parts.joined(separator: "\n"))
    }

    /// Runs inside the generation task `dispatch` started: proposes a plan
    /// and puts it up for review. Executes nothing.
    func planGraph(task: String, profile: MobileProviderProfile, apiKey: String, assistantID: UUID, conversationID: UUID, options: MobileTurnOptions) async throws {
        let policy = graph.policy
        guard policy.enabled else { throw TaskGraphNotice("Task Graphs are off in Settings, so the task was not planned.") }
        guard graph.review == nil else { throw TaskGraphNotice("Another task graph plan is waiting for review.") }
        let limits = policy.limits
        // Cutting the task would drop the user's constraints: refuse instead.
        guard task.utf8.count <= limits.textBytes else {
            throw TaskGraphNotice("The task is longer than \(limits.textBytes) bytes. Shorten it to plan a task graph.")
        }
        graph.isPlanning = true
        graph.conversationID = conversationID
        graph.messageID = assistantID
        defer {
            graph.isPlanning = false
            graphControl.meter = nil
        }
        let catalog = try graphCatalog(options: options, conversationID: conversationID)
        let graphID = "graph-" + String(UUID().uuidString.replacingOccurrences(of: "-", with: "").prefix(16)).lowercased()
        let envelope = TaskGraphPrompts.plannerEnvelope(
            graphID: graphID, task: task, allowed: catalog.allowed.sorted(), readOnly: catalog.readOnly.sorted(),
            summaries: catalog.summaries, maxNodes: policy.maxNodes, budget: policy.budget
        )
        let window = contextWindow(for: profile)
        let deadline = Date().addingTimeInterval(TimeInterval(policy.plannerTimeoutSeconds))
        graphControl.meter = TaskGraphMeter(limits: policy.budget, deadline: deadline, contextWindow: window)
        graphControl.usageEstimated = false
        updateGraphRecord(on: assistantID) { $0.phase = .planning; $0.budget = policy.budget }

        var lastError: Error = TaskGraphError("the planner returned no plan")
        var planned: TaskGraph?
        for attempt in 0..<2 where planned == nil {
            let content = attempt == 0 ? envelope : TaskGraphPrompts.plannerRepair(error: lastError.localizedDescription, envelope: envelope)
            // No tools, no chat history, no memories: only the task and the
            // app's own capability lists. Tool calls in the reply are ignored.
            let reply: ChatTurnResult
            do {
                reply = try await withGraphDeadline(deadline) { [self] in
                    try await streamModel(
                        profile: profile, apiKey: apiKey,
                        messages: [["role": "system", "content": TaskGraphPrompts.plannerSystem], ["role": "user", "content": content]],
                        tools: nil, reasoning: options.reasoning, bubble: nil, graphReply: TaskGraphPolicy.plannerReserve
                    )
                }
            } catch {
                // A failed or timed-out planner request still counts: it was
                // charged in full when it was admitted.
                updateGraphRecord(on: assistantID) { $0.used = self.graphControl.meter?.used ?? .zero; $0.usageEstimated = true }
                if graphControl.deadlineExpired, !Task.isCancelled {
                    throw TaskGraphBudgetError("Planning reached its \(policy.plannerTimeoutSeconds)-second limit (Settings › Task Graphs › Planning time).")
                }
                throw error
            }
            do {
                var spec = try TaskGraphDecoder.decode(TaskGraphDecoder.planText(reply.text), limits: limits)
                // The planner cannot change the task or the graph's id.
                spec.id = graphID
                spec.goal = task
                let proposed = try TaskGraph(spec, limits: limits)
                try proposed.checkCapabilities(allowed: catalog.allowed, readOnly: catalog.readOnly)
                planned = try TaskGraphBounds.bound(proposed, policy: policy, plannerUsed: graphControl.meter?.used ?? .zero, contextWindow: window)
            } catch {
                lastError = error
            }
        }
        let plannerUsed = graphControl.meter?.used ?? .zero
        guard let planned else {
            updateGraphRecord(on: assistantID) { $0.used = plannerUsed; $0.usageEstimated = self.graphControl.usageEstimated }
            throw lastError
        }
        let review = TaskGraphReview(
            graph: planned, conversationID: conversationID, messageID: assistantID, profileID: profile.id,
            options: options, plannerUsed: plannerUsed,
            environment: try graphEnvironment(conversationID: conversationID, profile: profile, options: options),
            checkpoint: nil,
            contactsExternal: planned.nodes.contains { $0.tools.contains { TaskGraphTools.effect(of: $0) == .external } },
            mayChange: planned.nodes.contains { $0.tools.contains { TaskGraphTools.effect(of: $0) != .read } }
        )
        graph.review = review
        updateGraphRecord(on: assistantID) { record in
            record.phase = .review
            record.graphID = planned.id
            record.digest = planned.digest
            record.nodes = Self.recordNodes(planned, run: nil)
            record.used = plannerUsed
            record.usageEstimated = self.graphControl.usageEstimated
            record.contactsExternal = review.contactsExternal
            record.outcome = "Review the plan. Nothing runs until you approve it."
        }
    }

    /// Marks a planning reply as stopped or failed. Returns false when the
    /// reply is not a graph's.
    func stopGraphPlanning(on assistantID: UUID, reason: String) -> Bool {
        guard message(id: assistantID)?.taskGraph != nil else { return false }
        updateGraphRecord(on: assistantID) { record in
            guard record.phase == .planning else { return }
            record.phase = .failed
            record.outcome = reason
        }
        return true
    }

    // MARK: - Review, approval, cancel

    /// Discards the plan under review; nothing ran.
    func discardGraphReview(reason: String = "Plan discarded; nothing ran.") {
        guard let review = graph.review else { return }
        graph.review = nil
        updateGraphRecord(on: review.messageID) { record in
            if review.checkpoint == nil {
                record.phase = .cancelled
                record.outcome = reason
            }
        }
        persistConversation(review.conversationID, touch: false)
        dequeueNextIfNeeded()
    }

    /// Approves the plan under review. `digest` must be the shown digest or
    /// an unambiguous prefix of at least 8 characters of it. Approval binds
    /// the plan and the environment it was reviewed under; it approves no
    /// tool call.
    func approveGraph(digest: String) {
        guard let review = graph.review else { errorMessage = "No task graph plan is waiting for approval."; return }
        guard conversations.first(where: { $0.id == review.conversationID })?.localBinding == nil else {
            errorMessage = LocalCapabilities.graphUnavailable
            return
        }
        let given = digest.trimmingCharacters(in: .whitespacesAndNewlines).lowercased()
        guard given.count >= 8, review.digest.hasPrefix(given) else {
            errorMessage = "That digest does not match the plan under review (\(review.shortDigest))."
            return
        }
        guard graph.policy.enabled else { errorMessage = "Task Graphs are off in Settings."; return }
        guard !isGenerating else { errorMessage = "Wait for the current reply to finish, then approve."; return }
        guard currentConversationID == review.conversationID || currentConversationID == nil else {
            errorMessage = "Open the chat the plan belongs to before approving it."
            return
        }
        guard let index = conversationIndex(review.conversationID),
              let profile = profiles.first(where: { $0.id == review.profileID }),
              (conversations[index].profileID ?? review.profileID) == review.profileID else {
            errorMessage = "The chat's provider changed since the plan was made. Plan the task again."
            return
        }
        let current: String
        let catalog: (tools: [[String: Any]], allowed: Set<String>, readOnly: Set<String>, summaries: [String: String], bindings: [String: MobileMCPBinding], attachments: [ChatDocument])
        do {
            current = try graphEnvironment(conversationID: review.conversationID, profile: profile, options: review.options)
            catalog = try graphCatalog(options: review.options, conversationID: review.conversationID)
        } catch {
            errorMessage = "The chat's tools changed since the plan was made (\(error.localizedDescription)). Plan the task again."
            return
        }
        guard current == review.environment else {
            errorMessage = "The chat's provider, tools, attachments, MCP servers or Task Graphs settings changed since the plan was made. Plan the task again."
            return
        }
        let policy = graph.policy
        var run: TaskGraphRun
        do {
            if let checkpoint = review.checkpoint {
                guard checkpoint.resumeFingerprint == resumeFingerprint(conversationID: review.conversationID, profile: profile) else {
                    throw TaskGraphNotice("The provider, model or attachments changed since this graph ran, so its finished steps cannot be reused. Plan the task again.")
                }
                let remaining = max(0, policy.maxDuration - checkpoint.elapsed)
                let prefix = review.graph.id + "|"
                run = try TaskGraphRun.restore(
                    checkpoint, limits: policy.limits, budget: policy.budget,
                    allowedTools: catalog.allowed, readOnlyTools: catalog.readOnly, approvedDigest: given.count == 64 ? given : review.digest,
                    deadline: Date().addingTimeInterval(remaining),
                    availableBodies: Set(graphControl.bodies.keys.filter { $0.hasPrefix(prefix) }.map { String($0.dropFirst(prefix.count)) })
                )
                graphControl.elapsedBefore = checkpoint.elapsed
                graphControl.createdAt = checkpoint.createdAt
                graphControl.revision = checkpoint.revision
            } else {
                run = try TaskGraphRun(
                    graph: review.graph, budget: policy.budget, allowedTools: catalog.allowed, readOnlyTools: catalog.readOnly,
                    approvedDigest: review.digest, deadline: Date().addingTimeInterval(policy.maxDuration)
                )
                try run.charge(review.plannerUsed)
                graphControl.elapsedBefore = 0
                graphControl.createdAt = .now
                graphControl.revision = 0
                graphControl.answers = [:]
                // A new plan starts from nothing: earlier graphs' results go.
                graphControl.bodies = [:]
            }
        } catch {
            errorMessage = error.localizedDescription
            return
        }
        graph.review = nil
        graph.interrupted[review.conversationID] = nil
        startGraphExecution(review: review, run: run, profile: profile)
    }

    /// Cancels the plan under review, or stops the running graph for good.
    func cancelGraph() {
        if graph.review != nil {
            discardGraphReview()
            graph.notice = "Task graph plan discarded."
        } else if graphIsActive {
            graph.stopKind = .user
            stop()
        } else {
            errorMessage = "No task graph is running."
        }
    }

    /// Offers the chat's interrupted graph for review again. A resume is a
    /// new approval: the plan, its digest, the current tools and limits are
    /// checked again, and spent budget and time are kept.
    func resumeGraph(id: String?) {
        guard graph.policy.enabled else { errorMessage = "Task Graphs are off in Settings."; return }
        guard !isGenerating, graph.review == nil else { errorMessage = "Finish or cancel the current work first."; return }
        guard let conversationID = currentConversationID, let index = conversationIndex(conversationID) else {
            errorMessage = "Open the chat whose graph you want to resume."
            return
        }
        guard conversations[index].localBinding == nil else { errorMessage = LocalCapabilities.graphUnavailable; return }
        var checkpoint = graph.interrupted[conversationID]
        if checkpoint == nil, graph.policy.persistCheckpoints {
            do {
                checkpoint = try graphStore.load(conversationID)
            } catch {
                errorMessage = error.localizedDescription
                return
            }
        }
        guard let checkpoint else { errorMessage = "This chat has no interrupted task graph to resume."; return }
        guard id == nil || id == checkpoint.spec.id else { errorMessage = "This chat's saved graph is \(checkpoint.spec.id)."; return }
        guard !checkpoint.cancelled else { errorMessage = "That graph was cancelled and cannot be resumed. Plan the task again."; return }
        guard let profile = profile(for: conversations[index]) else { errorMessage = MobileChatError.noProvider.localizedDescription; return }
        guard let messageID = conversations[index].messages.last(where: { $0.taskGraph?.graphID == checkpoint.spec.id })?.id else {
            errorMessage = "The graph's message is no longer in this chat."
            return
        }
        let planned: TaskGraph
        do {
            planned = try TaskGraph(checkpoint.spec, limits: graph.policy.limits)
            guard planned.digest == checkpoint.planDigest else { throw TaskGraphRunError.corruptCheckpoint("the plan does not match its digest") }
        } catch {
            errorMessage = error.localizedDescription
            return
        }
        let options = MobileTurnOptions(
            toolsEnabled: toolsEnabled, reasoning: reasoning, mcpServerIDs: selectedMCPServerIDs,
            mcpGenerations: mcp.connections.mapValues(\.generation), agentEnabled: false, executionMode: .graph
        )
        do {
            graph.review = TaskGraphReview(
                graph: planned, conversationID: conversationID, messageID: messageID, profileID: profile.id, options: options,
                plannerUsed: .zero, environment: try graphEnvironment(conversationID: conversationID, profile: profile, options: options),
                checkpoint: checkpoint,
                contactsExternal: planned.nodes.contains { $0.tools.contains { TaskGraphTools.effect(of: $0) == .external } },
                mayChange: planned.nodes.contains { $0.tools.contains { TaskGraphTools.effect(of: $0) != .read } }
            )
        } catch {
            errorMessage = "The chat's tools are not available (\(error.localizedDescription))."
        }
    }

    /// Drops every graph trace of a chat that is deleted or cleared.
    func forgetGraph(in conversationID: UUID) {
        if graph.review?.conversationID == conversationID { graph.review = nil }
        graph.interrupted[conversationID] = nil
        graphStore.delete(conversationID)
    }

    // MARK: - Execution

    private func startGraphExecution(review: TaskGraphReview, run: TaskGraphRun, profile: MobileProviderProfile) {
        let conversationID = review.conversationID
        let messageID = review.messageID
        isGenerating = true
        generatingConversationID = conversationID
        activeTurn = (conversationID, profile)
        // Attachment or MCP text read by a finished step keeps outbound tools
        // asking in every later step, also after a resume.
        let tainted = run.nodes.values.contains { $0.readUntrustedContent }
        documentContentInTurn = tainted
        remoteContentInTurn = tainted
        mcpBindings = [:]
        mcpCalls = 0
        hasRuntimeProblem = false
        separateNextRound = false
        graph.stopKind = nil
        graph.run = run
        graph.conversationID = conversationID
        graph.messageID = messageID
        graphControl.startedAt = .now
        graphControl.refusedBatches = 0
        if let (c, m) = location(of: messageID) {
            conversations[c].messages[m].isStreaming = true
            conversations[c].messages[m].text = ""
        }
        syncGraphRecord(phase: .running)
        persistConversation(conversationID)
        beginReplyBackgroundTime()
        let options = review.options
        generationTask = Task {
            await runGraph(profile: profile, apiKey: apiKey(for: profile), options: options, conversationID: conversationID, messageID: messageID)
            finishGeneration(conversationID: conversationID, assistantID: messageID)
        }
    }

    private func runGraph(profile: MobileProviderProfile, apiKey: String, options: MobileTurnOptions, conversationID: UUID, messageID: UUID) async {
        let policy = graph.policy
        do {
            let catalog = try graphCatalog(options: options, conversationID: conversationID)
            mcpBindings = catalog.bindings
            while !Task.isCancelled, let run = graph.run, run.isOpen, let id = run.ready.first, let node = run.graph.node(id) {
                let attempt: TaskGraphAttempt
                do {
                    attempt = try graph.run!.start(id, now: .now)
                } catch {
                    syncGraphRecord(phase: .running)
                    continue // the node is now budget_exhausted
                }
                syncGraphRecord(phase: .running)
                // A step that can change something starts only once the
                // checkpoint that marks it running is saved.
                if policy.persistCheckpoints {
                    do {
                        try saveGraphCheckpoint(conversationID: conversationID, profile: profile)
                    } catch where node.effect != .read {
                        graph.run?.cancel(reason: "The checkpoint could not be saved (\(error.localizedDescription)), so a step that can change something was not started.")
                        break
                    } catch {}
                }
                let outcome = await runGraphNode(node, attempt: attempt, profile: profile, apiKey: apiKey, options: options, catalog: catalog, messageID: messageID)
                if Task.isCancelled { break }
                try? graph.run?.finish(attempt, outcome: outcome, now: .now)
                syncGraphRecord(phase: .running)
                if policy.persistCheckpoints { try? saveGraphCheckpoint(conversationID: conversationID, profile: profile) }
                persistConversation(conversationID)
            }
        } catch {
            // The chat's tools changed (an MCP server reconnected or was
            // removed): stop honestly, resumable after a new approval.
            graph.run?.interrupt(reason: error.localizedDescription)
            errorMessage = "The task graph stopped: \(error.localizedDescription)"
        }
        if Task.isCancelled {
            switch graph.stopKind {
            case .lifecycle?: graph.run?.interrupt(reason: "The app was suspended.")
            default: graph.run?.cancel(reason: "Stopped by you.")
            }
        }
        finalizeGraph(conversationID: conversationID, messageID: messageID, profile: profile)
    }

    /// One verified attempt of one node, through the shared kernel.
    private func runGraphNode(
        _ node: TaskGraphNode,
        attempt: TaskGraphAttempt,
        profile: MobileProviderProfile,
        apiKey: String,
        options: MobileTurnOptions,
        catalog: (tools: [[String: Any]], allowed: Set<String>, readOnly: Set<String>, summaries: [String: String], bindings: [String: MobileMCPBinding], attachments: [ChatDocument]),
        messageID: UUID
    ) async -> TaskGraphOutcome {
        guard let run = graph.run else { return TaskGraphOutcome(state: .cancelled) }
        graph.nodeSourceRefs = []
        graph.nodeReadUntrusted = false
        graph.nodeNeedsInput = nil
        graphControl.meter = TaskGraphMeter(limits: attempt.reserved, deadline: attempt.deadline, contextWindow: contextWindow(for: profile))
        defer { graphControl.meter = nil }

        // Only declared inputs, only from memory, framed as data.
        var inputs: [(ref: String, digest: String, body: String)] = []
        for artifact in run.inputs(for: node.id) {
            guard let body = graphControl.bodies[run.graph.id + "|" + artifact.ref] else {
                return TaskGraphOutcome(state: .failed, reason: "input \(artifact.ref) is no longer available")
            }
            inputs.append((artifact.ref, artifact.digest, body))
        }
        let tools = catalog.tools.filter { definition in
            ((definition["function"] as? [String: Any])?["name"] as? String).map(node.tools.contains) ?? false
        }
        let scope = TaskGraphNodeScope(nodeID: node.id, allowed: Set(node.tools).intersection(catalog.allowed))
        var system = TaskGraphPrompts.nodeSystem(base: Self.formattingInstructions, tools: node.tools)
        if node.tools.contains(where: { $0.hasPrefix("document_") }), !catalog.attachments.isEmpty {
            system += "\n\n" + Self.documentInstructions(catalog.attachments)
        }
        let initial: [[String: Any]] = [
            ["role": "system", "content": system],
            ["role": "user", "content": TaskGraphPrompts.brief(node: node, graph: run.graph, inputs: inputs)]
        ]
        struct Work { var answer = ""; var verdict: String?; var problem: TaskGraphAcceptance.Problem?; var needsInput = false }
        let work: Work
        do {
            work = try await withGraphDeadline(attempt.deadline) { [self] in
                var messages = initial
                let rounds = try await runRounds(
                    &messages, profile: profile, apiKey: apiKey, tools: tools.isEmpty ? nil : tools,
                    offeredNames: scope.allowed, maxRounds: 6, assistantID: messageID, reasoning: options.reasoning, node: scope
                )
                if graph.nodeNeedsInput != nil { return Work(needsInput: true) }
                let (answer, isCutOff) = rounds.answered
                    ? (rounds.answer, rounds.isCutOff)
                    : try await forceAnswer(&messages, profile: profile, apiKey: apiKey, assistantID: messageID, reasoning: options.reasoning, node: scope)
                if let problem = TaskGraphAcceptance.deterministicProblem(answer: answer, isCutOff: isCutOff, returnedRefs: graph.nodeSourceRefs) {
                    return Work(answer: answer, problem: problem)
                }
                try graph.run?.verifying(attempt)
                syncGraphRecord(phase: .running)
                // A separate request: no tools, no history, a fresh context.
                let evidence = AgentPrompts.evidence(from: Array(messages.dropFirst(initial.count)))
                let framed = inputs.map { TaskGraphPrompts.frame(ref: $0.ref, digest: $0.digest, body: $0.body) }
                let check = try await streamModel(
                    profile: profile, apiKey: apiKey,
                    messages: [["role": "user", "content": TaskGraphPrompts.verifier(node: node, evidence: evidence, inputs: framed, answer: answer)]],
                    tools: nil, reasoning: options.reasoning, bubble: nil, graphReply: TaskGraphPolicy.verdictReply(criteria: node.criteria.count)
                )
                return Work(answer: answer, verdict: check.isCutOff ? nil : check.text)
            }
        } catch {
            var outcome = TaskGraphOutcome(state: .failed, reason: TaskGraphText.bounded(error.localizedDescription))
            if error is TaskGraphBudgetError || (error as? MobileChatError).map({ if case .replyTooLong = $0 { true } else { false } }) == true {
                outcome.state = .budgetExhausted
            } else if error is CancellationError || Task.isCancelled {
                outcome.state = .cancelled
            }
            outcome.used = graphControl.meter?.used ?? .zero
            outcome.readUntrustedContent = graph.nodeReadUntrusted
            return outcome
        }
        var outcome = TaskGraphOutcome(state: .failed, used: graphControl.meter?.used ?? .zero, readUntrustedContent: graph.nodeReadUntrusted)
        if work.needsInput {
            outcome.state = .waitingForInput
            outcome.reason = "The step needed input: " + (graph.nodeNeedsInput ?? "")
            return outcome
        }
        if let problem = work.problem {
            outcome.code = problem.code
            outcome.reason = problem.reason
            return outcome
        }
        guard let assessments = TaskGraphAcceptance.parseVerdict(work.verdict ?? "", criteria: node.criteria.count) else {
            outcome.state = .verificationUnavailable
            outcome.reason = "The verifier's reply did not assess every criterion exactly once, so the step is not verified."
            return outcome
        }
        outcome.assessments = assessments
        outcome.state = .succeeded
        let answer = work.answer.trimmingCharacters(in: .whitespacesAndNewlines)
        graphControl.answers[node.id] = TaskGraphText.clip(answer, bytes: 32 * 1_024)
        let body = TaskGraphText.clip(answer, bytes: TaskGraphText.maxInputBytes)
        let digest = TaskGraphCanonical.sha256(body)
        for output in node.outputs {
            graphControl.bodies[run.graph.id + "|" + node.id + "/" + output.name] = body
            outcome.artifacts.append(TaskGraphArtifact(
                name: output.name, type: output.type, producer: node.id, attempt: attempt.number, digest: digest,
                byteCount: body.utf8.count, provenance: "step \(node.id), attempt \(attempt.number)", createdAt: .now
            ))
        }
        return outcome
    }

    /// Runs `body` until `deadline`. On expiry the work is cancelled through
    /// the same path as Stop (a pending approval is declined exactly once)
    /// and a budget error is thrown instead of a cancellation.
    func withGraphDeadline<T>(_ deadline: Date?, _ body: @escaping @MainActor () async throws -> T) async throws -> T {
        graphControl.deadlineExpired = false
        if let deadline, Date() >= deadline { throw TaskGraphBudgetError("The task graph's time limit was reached.") }
        let work = Task { @MainActor in try await body() }
        let watchdog = deadline.map { deadline in
            Task { @MainActor [weak self] in
                try? await Task.sleep(for: .seconds(max(0, deadline.timeIntervalSinceNow)))
                guard !Task.isCancelled, let self else { return }
                self.graphControl.deadlineExpired = true
                work.cancel()
                self.pendingToolApproval = nil
                self.approvalContinuation?.resume(returning: false)
                self.approvalContinuation = nil
                self.pendingQuestion = nil
                self.questionContinuation?.resume(returning: "")
                self.questionContinuation = nil
            }
        }
        defer { watchdog?.cancel() }
        do {
            return try await withTaskCancellationHandler {
                try await work.value
            } onCancel: {
                work.cancel()
            }
        } catch {
            if graphControl.deadlineExpired, !Task.isCancelled {
                throw TaskGraphBudgetError("The time limit was reached while the step ran.")
            }
            throw error
        }
    }

    // MARK: - Ending, records, checkpoints

    private func finalizeGraph(conversationID: UUID, messageID: UUID, profile: MobileProviderProfile) {
        guard let run = graph.run else { return }
        let summary = run.summary
        let total = run.graph.order.count
        let verified = "\(summary.succeeded.count) of \(total) steps verified"
        // Results of steps no succeeded step consumed: the graph's results.
        let results = summary.succeeded.filter { id in
            !run.graph.nodes.contains { $0.dependsOn.contains(id) && summary.succeeded.contains($0.id) }
        }
        func section(_ ids: [String]) -> String {
            ids.compactMap { id -> String? in
                guard let answer = graphControl.answers[id], !answer.isEmpty else { return nil }
                return ids.count == 1 ? answer : "### \(id)\n\n\(answer)"
            }.joined(separator: "\n\n")
        }
        let text: String
        let phase: MobileTaskGraphRecord.Phase
        let outcome: String
        if summary.complete {
            phase = .finished
            outcome = "Complete · \(verified)."
            text = section(run.graph.sinks)
        } else {
            phase = summary.cancelled ? .cancelled : (summary.interrupted ? .interrupted : .finished)
            let unfinished = (summary.unfinished + summary.optionalUnfinished).map { "\($0) (\(run.status($0).state.label.lowercased()))" }.joined(separator: ", ")
            switch phase {
            case .cancelled: outcome = "Stopped · \(verified). Not resumable."
            case .interrupted: outcome = "Interrupted · \(verified). Resume it from this card or with /graph resume."
            default: outcome = "Incomplete · \(verified). Unfinished: \(unfinished)."
            }
            var body = "**Task graph \(phase == .finished ? "incomplete" : phase == .cancelled ? "stopped" : "interrupted"):** \(verified). Not finished: \(unfinished)."
            let partial = section(results)
            if !partial.isEmpty { body += "\n\n**Verified partial results** (the whole task is not complete):\n\n" + partial }
            text = body
        }
        if let (c, m) = location(of: messageID) { conversations[c].messages[m].text = text }
        syncGraphRecord(phase: phase, outcome: outcome)
        let checkpoint = makeCheckpoint(conversationID: conversationID, profile: profile)
        if summary.interrupted, !summary.cancelled { graph.interrupted[conversationID] = checkpoint }
        if graph.policy.persistCheckpoints {
            if summary.cancelled || summary.complete { graphStore.delete(conversationID) } else { try? saveGraphCheckpoint(conversationID: conversationID, profile: profile) }
        }
        graph.run = nil
        graph.nodeNeedsInput = nil
    }

    private func makeCheckpoint(conversationID: UUID, profile: MobileProviderProfile) -> TaskGraphCheckpoint? {
        guard let run = graph.run else { return nil }
        graphControl.revision += 1
        var checkpoint = run.checkpoint(
            conversationID: conversationID, revision: graphControl.revision, createdAt: graphControl.createdAt, now: .now,
            elapsed: graphControl.elapsedBefore + Date().timeIntervalSince(graphControl.startedAt)
        )
        checkpoint.resumeFingerprint = resumeFingerprint(conversationID: conversationID, profile: profile)
        return checkpoint
    }

    private func saveGraphCheckpoint(conversationID: UUID, profile: MobileProviderProfile) throws {
        guard let checkpoint = makeCheckpoint(conversationID: conversationID, profile: profile) else { return }
        try graphStore.save(checkpoint)
    }

    func updateGraphRecord(on messageID: UUID, _ change: (inout MobileTaskGraphRecord) -> Void) {
        guard let (c, m) = location(of: messageID), var record = conversations[c].messages[m].taskGraph else { return }
        change(&record)
        conversations[c].messages[m].taskGraph = record
    }

    /// Copies the run's state onto its message's card.
    private func syncGraphRecord(phase: MobileTaskGraphRecord.Phase, outcome: String? = nil) {
        guard let run = graph.run, let messageID = graph.messageID else { return }
        let live = run.used + (graphControl.meter?.used ?? .zero)
        let running = phase == .running
        updateGraphRecord(on: messageID) { record in
            record.phase = phase
            record.graphID = run.graph.id
            record.digest = run.graph.digest
            record.nodes = Self.recordNodes(run.graph, run: run)
            record.activeNode = running ? run.active?.node : nil
            record.used = live
            record.budget = run.budget
            record.usageEstimated = graphControl.usageEstimated
            record.contactsExternal = run.graph.nodes.contains { $0.tools.contains { TaskGraphTools.effect(of: $0) == .external } }
            record.startedAt = running ? graphControl.startedAt : nil
            record.elapsed = graphControl.elapsedBefore + (running ? 0 : Date().timeIntervalSince(graphControl.startedAt))
            record.complete = run.summary.complete && !running
            if let outcome { record.outcome = outcome } else if running { record.outcome = "" }
        }
    }

    static func recordNodes(_ graph: TaskGraph, run: TaskGraphRun?) -> [MobileTaskGraphRecord.Node] {
        graph.order.compactMap { id in
            guard let node = graph.node(id) else { return nil }
            let status = run?.status(id) ?? TaskGraphNodeStatus()
            return MobileTaskGraphRecord.Node(
                id: node.id, objective: node.objective, dependsOn: node.dependsOn, effect: node.effect, tools: node.tools,
                criteria: node.criteria, conditional: node.conditionalCriteria, optional: node.optional,
                state: status.state, reason: status.reason, attempts: status.attempts, assessments: status.assessments
            )
        }
    }
}
