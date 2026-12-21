import Foundation

/// One dispatch of a node. Results that carry a superseded attempt are
/// refused, so a late callback cannot change a newer attempt or run.
nonisolated struct TaskGraphAttempt: Equatable, Sendable {
    var node: String
    var number: Int
    var generation: Int
    /// The earlier of the graph's deadline and the node's own timeout.
    var deadline: Date?
    var reserved: TaskGraphUsage
}

/// What the app observed for one attempt. The executor fills it, never the
/// model.
nonisolated struct TaskGraphOutcome: Equatable, Sendable {
    var state: TaskGraphNodeState
    var reason = ""
    var assessments: [TaskGraphAssessment] = []
    var code: TaskGraphFailureCode?
    var artifacts: [TaskGraphArtifact] = []
    var used: TaskGraphUsage = .zero
    var readUntrustedContent = false
}

/// The run's honest summary: complete only when every required node
/// succeeded.
nonisolated struct TaskGraphSummary: Equatable, Sendable {
    var complete: Bool
    var cancelled: Bool
    var interrupted: Bool
    var succeeded: [String]
    var unfinished: [String]
    var optionalUnfinished: [String]
}

/// Errors from a run's state transitions.
nonisolated enum TaskGraphRunError: LocalizedError, Equatable, Sendable {
    case notApproved
    case notAllowed(String)
    case notReady(String)
    case staleAttempt
    case outOfBudget(String)
    case terminated
    case busy
    case corruptCheckpoint(String)

    var errorDescription: String? {
        switch self {
        case .notApproved: "The task graph is not approved."
        case .notAllowed(let detail): "The task graph asks for a tool that is not available: \(detail)"
        case .notReady(let node): "Node \(node) is not ready."
        case .staleAttempt: "That result belongs to an earlier attempt."
        case .outOfBudget(let detail): "The task graph budget is exhausted: \(detail)"
        case .terminated: "The task graph run has ended."
        case .busy: "A node is running."
        case .corruptCheckpoint(let detail): "The saved task graph is damaged: \(detail)"
        }
    }
}

/// The mutable state of one execution of a graph: a deterministic state
/// machine, ported from the reference scheduler. Nodes run one at a time.
nonisolated struct TaskGraphRun: Equatable, Sendable {
    let graph: TaskGraph
    let budget: TaskGraphUsage
    let allowedTools: Set<String>
    let readOnlyTools: Set<String>
    let approvedDigest: String
    let deadline: Date?
    private(set) var nodes: [String: TaskGraphNodeStatus]
    private(set) var used: TaskGraphUsage = .zero
    private(set) var active: TaskGraphAttempt?
    private(set) var generation = 0
    private(set) var cancelled = false
    /// Stopped by the app's lifecycle rather than by the user; resumable
    /// after a fresh approval.
    private(set) var interrupted = false

    /// Admits a graph under the app's tools and the user's approval. Every
    /// graph needs approval on iOS, read-only or not.
    init(
        graph: TaskGraph,
        budget: TaskGraphUsage,
        allowedTools: Set<String>,
        readOnlyTools: Set<String>,
        approvedDigest: String,
        deadline: Date?
    ) throws {
        guard approvedDigest == graph.digest else { throw TaskGraphRunError.notApproved }
        do {
            try graph.checkCapabilities(allowed: allowedTools, readOnly: readOnlyTools)
        } catch {
            throw TaskGraphRunError.notAllowed((error as? TaskGraphError)?.message ?? error.localizedDescription)
        }
        self.graph = graph
        self.budget = budget
        self.allowedTools = allowedTools
        self.readOnlyTools = readOnlyTools
        self.approvedDigest = approvedDigest
        self.deadline = deadline
        nodes = Dictionary(uniqueKeysWithValues: graph.order.map { ($0, TaskGraphNodeStatus()) })
    }

    func status(_ id: String) -> TaskGraphNodeStatus { nodes[id] ?? TaskGraphNodeStatus() }

    /// What the run has spent, including the active reservation.
    var spent: TaskGraphUsage { active.map { used + $0.reserved } ?? used }

    /// Whether the run can still schedule nodes.
    var isOpen: Bool { !cancelled && !interrupted }

    /// Charges planning usage before nodes run.
    mutating func charge(_ usage: TaskGraphUsage) throws {
        used = used + usage
        if spent.exceeds(budget) { throw TaskGraphRunError.outOfBudget("planning used more than the graph budget") }
    }

    /// The nodes that may start now, in graph order. Empty while a node is
    /// active: nodes run one at a time.
    var ready: [String] {
        guard isOpen, active == nil else { return [] }
        return graph.order.filter { id in
            guard nodes[id]?.state == .pending, let node = graph.node(id) else { return false }
            return node.dependsOn.allSatisfy { nodes[$0]?.state == .succeeded }
        }
    }

    /// Reserves the node's whole limit before anything is dispatched. A node
    /// that no longer fits, or a run past its deadline, is budget_exhausted.
    mutating func start(_ id: String, now: Date) throws -> TaskGraphAttempt {
        guard isOpen else { throw TaskGraphRunError.terminated }
        guard ready.contains(id), let node = graph.node(id) else { throw TaskGraphRunError.notReady(id) }
        let expired = deadline.map { now >= $0 } ?? false
        if expired || (used + node.limits).exceeds(budget) {
            nodes[id]?.state = .budgetExhausted
            nodes[id]?.reason = expired ? "the graph's time limit was reached" : "the node's limits do not fit the remaining graph budget"
            blockDependants()
            throw TaskGraphRunError.outOfBudget(id)
        }
        generation += 1
        nodes[id]?.attempts += 1
        nodes[id]?.state = .running
        nodes[id]?.reason = ""
        var attemptDeadline = deadline
        if let timeout = node.timeoutSeconds {
            let end = now.addingTimeInterval(TimeInterval(timeout))
            if attemptDeadline.map({ end < $0 }) ?? true { attemptDeadline = end }
        }
        let attempt = TaskGraphAttempt(node: id, number: nodes[id]!.attempts, generation: generation, deadline: attemptDeadline, reserved: node.limits)
        active = attempt
        return attempt
    }

    /// Records that the attempt's work is being checked.
    mutating func verifying(_ attempt: TaskGraphAttempt) throws {
        guard isCurrent(attempt), nodes[attempt.node]?.state == .running else { throw TaskGraphRunError.staleAttempt }
        nodes[attempt.node]?.state = .verifying
    }

    /// Settles the active attempt. A claimed success without complete proof
    /// becomes a failure with its code, and an attempt that finished past
    /// its deadline or over its limits cannot succeed.
    mutating func finish(_ attempt: TaskGraphAttempt, outcome: TaskGraphOutcome, now: Date) throws {
        guard isCurrent(attempt), let node = graph.node(attempt.node) else { throw TaskGraphRunError.staleAttempt }
        active = nil
        used = used + outcome.used
        var outcome = outcome
        var status = nodes[attempt.node]!
        status.assessments = TaskGraphAcceptance.sanitize(outcome.assessments, criteria: node.criteria.count)
        status.code = outcome.code
        status.used = status.used + outcome.used
        status.readUntrustedContent = status.readUntrustedContent || outcome.readUntrustedContent
        outcome.assessments = status.assessments
        if outcome.state == .succeeded {
            if let problem = TaskGraphAcceptance.missingProof(node: node, outcome: outcome) {
                outcome.state = .failed
                outcome.reason = problem.reason
                status.code = problem.code
            }
            if let deadline = attempt.deadline, now > deadline {
                outcome.state = .budgetExhausted
                outcome.reason = "finished after the deadline"
            }
            if outcome.used.exceeds(attempt.reserved) {
                outcome.state = .budgetExhausted
                outcome.reason = "spent more than the node's limits"
            }
        }
        switch outcome.state {
        case .succeeded:
            status.state = .succeeded
            status.reason = ""
            status.code = nil
            status.artifacts = outcome.artifacts.map { artifact in
                var stamped = artifact
                stamped.producer = attempt.node
                stamped.attempt = attempt.number
                stamped.provenance = TaskGraphText.bounded(artifact.provenance, bytes: 128)
                stamped.ephemeral = true
                return stamped
            }
            nodes[attempt.node] = status
            return
        case .failed:
            // An effect that may have happened is never repeated.
            if node.effect == .read, status.attempts < max(1, node.maxAttempts) {
                status.state = .pending
                status.reason = TaskGraphText.bounded(outcome.reason)
                nodes[attempt.node] = status
                return
            }
        case .blocked, .waitingForInput, .cancelled, .interrupted, .budgetExhausted, .verificationUnavailable:
            break
        case .pending, .running, .verifying:
            outcome.state = .failed
            outcome.reason = "the executor reported \(outcome.state.rawValue)"
        }
        status.state = outcome.state
        status.reason = TaskGraphText.bounded(outcome.reason)
        status.artifacts = []
        nodes[attempt.node] = status
        blockDependants()
    }

    /// Stops scheduling for good. A mutating node that was running is
    /// interrupted, because its effect is unknown. Not resumable.
    mutating func cancel(reason: String) {
        guard !cancelled else { return }
        cancelled = true
        settleActive(reason: reason, readState: .cancelled)
        for id in graph.order where nodes[id]?.state == .pending {
            nodes[id]?.state = .cancelled
            nodes[id]?.reason = TaskGraphText.bounded(reason)
        }
    }

    /// Stops scheduling because the app could not keep running (screen lock
    /// with external tools, provider loss). A running read node goes back to
    /// pending if it has attempts left; a mutating one is interrupted and
    /// never replayed. Resumable after a fresh approval.
    mutating func interrupt(reason: String) {
        guard isOpen else { return }
        interrupted = true
        if let attempt = active, let node = graph.node(attempt.node) {
            used = used + attempt.reserved
            active = nil
            if node.effect != .read {
                nodes[attempt.node]?.state = .interrupted
                nodes[attempt.node]?.reason = "interrupted while it could change something; check what happened before resuming"
            } else if (nodes[attempt.node]?.attempts ?? 0) < max(1, node.maxAttempts) {
                nodes[attempt.node]?.state = .pending
                nodes[attempt.node]?.reason = "interrupted; it runs again on resume"
            } else {
                nodes[attempt.node]?.state = .failed
                nodes[attempt.node]?.reason = "interrupted with no attempts left"
            }
            blockDependants()
        }
        _ = reason
    }

    private mutating func settleActive(reason: String, readState: TaskGraphNodeState) {
        guard let attempt = active, let node = graph.node(attempt.node) else { return }
        nodes[attempt.node]?.state = node.effect == .read ? readState : .interrupted
        nodes[attempt.node]?.reason = TaskGraphText.bounded(reason)
        used = used + attempt.reserved
        active = nil
    }

    /// Discards a node's proof, and that of everything that consumed it.
    /// Read nodes become pending again (or fail when out of attempts);
    /// mutating nodes are blocked for reconciliation and never replayed.
    mutating func invalidate(_ id: String, reason: String) throws {
        guard isOpen else { throw TaskGraphRunError.terminated }
        guard active == nil else { throw TaskGraphRunError.busy }
        guard nodes[id] != nil else { throw TaskGraphRunError.notReady(id) }
        var stale: Set<String> = [id]
        for other in graph.order {
            let node = graph.node(other)!
            if node.dependsOn.contains(where: stale.contains) { stale.insert(other) }
            guard stale.contains(other), var status = nodes[other], !(status.attempts == 0 && status.state == .pending) else { continue }
            status.artifacts = []
            status.code = nil
            status.assessments = []
            if node.effect != .read, status.attempts > 0 {
                status.state = .blocked
                status.reason = TaskGraphText.bounded("needs reconciliation: " + reason)
            } else if status.attempts >= max(1, node.maxAttempts) {
                status.state = .failed
                status.reason = TaskGraphText.bounded("stale with no attempts left: " + reason)
            } else {
                status.state = .pending
                status.reason = TaskGraphText.bounded(reason)
            }
            nodes[other] = status
        }
        blockDependants()
    }

    private static let waitingReason = "a dependency did not succeed"

    /// Marks pending nodes whose dependencies can no longer succeed, and
    /// releases blocks that an invalidation lifted.
    private mutating func blockDependants() {
        for id in graph.order {
            guard var status = nodes[id], let node = graph.node(id) else { continue }
            guard status.state == .pending || (status.state == .blocked && status.reason == Self.waitingReason) else { continue }
            let dead = node.dependsOn.contains { dependency in
                switch nodes[dependency]?.state {
                case .pending?, .running?, .verifying?, .succeeded?: false
                default: true
                }
            }
            if dead {
                status.state = .blocked
                status.reason = Self.waitingReason
            } else if status.state == .blocked {
                status.state = .pending
                status.reason = ""
            }
            nodes[id] = status
        }
    }

    var summary: TaskGraphSummary {
        var summary = TaskGraphSummary(complete: false, cancelled: cancelled, interrupted: interrupted, succeeded: [], unfinished: [], optionalUnfinished: [])
        for id in graph.order {
            if nodes[id]?.state == .succeeded {
                summary.succeeded.append(id)
            } else if graph.node(id)?.optional == true {
                summary.optionalUnfinished.append(id)
            } else {
                summary.unfinished.append(id)
            }
        }
        summary.complete = !cancelled && !interrupted && summary.unfinished.isEmpty
        return summary
    }

    /// Only the artifacts `id` declared as inputs, from succeeded direct
    /// dependencies; never a predecessor's whole output.
    func inputs(for id: String) -> [TaskGraphArtifact] {
        guard let node = graph.node(id) else { return [] }
        return node.dependsOn.flatMap { dependency in
            (nodes[dependency]?.artifacts ?? []).filter { node.inputs.contains("\(dependency)/\($0.name)") }
        }
    }

    /// Whether a node that can still run takes `ref` ("node/output") as input.
    func stillNeeded(_ ref: String) -> Bool {
        graph.order.contains { id in nodes[id]?.state == .pending && graph.node(id)?.inputs.contains(ref) == true }
    }

    private func isCurrent(_ attempt: TaskGraphAttempt) -> Bool {
        active?.node == attempt.node && active?.generation == attempt.generation
    }

    // MARK: Checkpoints

    func checkpoint(conversationID: UUID, revision: Int, createdAt: Date, now: Date, elapsed: TimeInterval) -> TaskGraphCheckpoint {
        TaskGraphCheckpoint(
            version: TaskGraphCheckpoint.currentVersion,
            conversationID: conversationID,
            revision: revision,
            planDigest: graph.digest,
            createdAt: createdAt,
            updatedAt: now,
            spec: graph.spec,
            used: used,
            elapsed: elapsed,
            generation: generation,
            cancelled: cancelled,
            interrupted: interrupted,
            activeNode: active?.node,
            activeReserved: active?.reserved,
            nodes: nodes
        )
    }

    /// Rebuilds a run from an untrusted checkpoint under the current tools,
    /// budget and approval. A succeeded node without complete proof, or
    /// whose dependencies did not succeed, makes the checkpoint corrupt. A
    /// node that was running is interrupted (write, external) or scheduled
    /// again within its attempts (read). A result whose body is not in
    /// `availableBodies` is invalidated when a node that can still run needs
    /// it. Saved budgets are never trusted; spent usage is kept.
    static func restore(
        _ checkpoint: TaskGraphCheckpoint,
        limits: TaskGraphLimits,
        budget: TaskGraphUsage,
        allowedTools: Set<String>,
        readOnlyTools: Set<String>,
        approvedDigest: String,
        deadline: Date?,
        availableBodies: Set<String>
    ) throws -> TaskGraphRun {
        guard checkpoint.version == TaskGraphCheckpoint.currentVersion else {
            throw TaskGraphRunError.corruptCheckpoint("unsupported version \(checkpoint.version)")
        }
        guard !checkpoint.cancelled else { throw TaskGraphRunError.corruptCheckpoint("that run was cancelled; plan it again") }
        let graph: TaskGraph
        do {
            graph = try TaskGraph(checkpoint.spec, limits: limits)
        } catch {
            throw TaskGraphRunError.corruptCheckpoint(error.localizedDescription)
        }
        guard graph.digest == checkpoint.planDigest else { throw TaskGraphRunError.corruptCheckpoint("the plan does not match its digest") }
        guard Set(checkpoint.nodes.keys) == Set(graph.order) else { throw TaskGraphRunError.corruptCheckpoint("node list mismatch") }
        guard checkpoint.used.modelRequests >= 0, checkpoint.used.tokens >= 0, checkpoint.used.toolCalls >= 0,
              checkpoint.generation >= 0, checkpoint.elapsed >= 0 else {
            throw TaskGraphRunError.corruptCheckpoint("negative usage")
        }
        var run = try TaskGraphRun(
            graph: graph, budget: budget, allowedTools: allowedTools, readOnlyTools: readOnlyTools,
            approvedDigest: approvedDigest, deadline: deadline
        )
        run.used = checkpoint.used
        run.generation = checkpoint.generation
        for id in graph.order {
            let node = graph.node(id)!
            let saved = checkpoint.nodes[id]!
            guard (0...(max(1, node.maxAttempts) + 1)).contains(saved.attempts) else {
                throw TaskGraphRunError.corruptCheckpoint("node \(id) has \(saved.attempts) attempts")
            }
            var status = TaskGraphNodeStatus(
                state: saved.state,
                reason: TaskGraphText.bounded(saved.reason),
                attempts: saved.attempts,
                code: saved.code,
                assessments: TaskGraphAcceptance.sanitize(saved.assessments, criteria: node.criteria.count),
                artifacts: [],
                used: saved.used,
                readUntrustedContent: saved.readUntrustedContent
            )
            switch saved.state {
            case .pending:
                break
            case .running, .verifying:
                guard saved.attempts > 0 else { throw TaskGraphRunError.corruptCheckpoint("active node \(id) has no attempts") }
                if checkpoint.activeNode == id, let reserved = checkpoint.activeReserved {
                    run.used = run.used + reserved
                }
                if node.effect != .read {
                    status.state = .interrupted
                    status.reason = "interrupted while it could change something; check what happened before resuming"
                } else if saved.attempts < max(1, node.maxAttempts) {
                    status.state = .pending
                    status.reason = "interrupted; it runs again"
                } else {
                    status.state = .failed
                    status.reason = "interrupted with no attempts left"
                }
            case .succeeded:
                guard saved.attempts > 0 else { throw TaskGraphRunError.corruptCheckpoint("succeeded node \(id) has no attempts") }
                // Artifacts are re-derived, never copied: only the fields the
                // acceptance check needs, bounded, for the declared outputs.
                status.artifacts = saved.artifacts.compactMap { artifact in
                    guard node.outputs.contains(where: { $0.name == artifact.name && $0.type == artifact.type }),
                          artifact.digest.count == 64, artifact.digest.allSatisfy(\.isHexDigit),
                          (0...TaskGraphText.maxInputBytes).contains(artifact.byteCount) else { return nil }
                    var clean = artifact
                    clean.producer = id
                    clean.provenance = TaskGraphText.bounded(artifact.provenance, bytes: 128)
                    clean.ephemeral = true
                    return clean
                }
                let claimed = TaskGraphOutcome(state: .succeeded, assessments: status.assessments, artifacts: status.artifacts)
                if let problem = TaskGraphAcceptance.missingProof(node: node, outcome: claimed) {
                    throw TaskGraphRunError.corruptCheckpoint("succeeded node \(id) lacks proof: \(problem.reason)")
                }
                for dependency in node.dependsOn where run.nodes[dependency]?.state != .succeeded {
                    throw TaskGraphRunError.corruptCheckpoint("succeeded node \(id) depends on unfinished \(dependency)")
                }
            case .failed, .blocked, .waitingForInput, .cancelled, .interrupted, .budgetExhausted, .verificationUnavailable:
                break
            }
            run.nodes[id] = status
        }
        run.blockDependants()
        // A consumer that can still run needs its inputs' bodies, which live
        // only in memory: without them the producer's result is stale.
        let stale = graph.order.filter { id in
            guard run.nodes[id]?.state == .succeeded else { return false }
            return (run.nodes[id]?.artifacts ?? []).contains { !availableBodies.contains($0.ref) && run.stillNeeded($0.ref) }
        }
        for id in stale where run.nodes[id]?.state == .succeeded {
            try run.invalidate(id, reason: "its result is no longer in memory")
        }
        return run
    }
}

/// The versioned, bounded checkpoint of a run. It holds the plan, node
/// states, assessments and artifact digests; never result bodies, tool
/// output, reasoning, approvals or credentials. Loaded checkpoints are
/// untrusted input: `TaskGraphRun.restore` revalidates every field.
nonisolated struct TaskGraphCheckpoint: Codable, Equatable, Sendable {
    static let currentVersion = 1

    var version: Int
    var conversationID: UUID
    var revision: Int
    var planDigest: String
    var createdAt: Date
    var updatedAt: Date
    var spec: TaskGraphSpec
    var used: TaskGraphUsage
    /// Seconds of graph time already spent; a resume does not reset it.
    var elapsed: TimeInterval
    var generation: Int
    var cancelled: Bool
    var interrupted: Bool
    var activeNode: String?
    var activeReserved: TaskGraphUsage?
    var nodes: [String: TaskGraphNodeStatus]
    /// A hash of the provider, model and attachments the steps ran with; a
    /// resume under different ones is refused. Holds no credential.
    var resumeFingerprint: String?
}
