import SwiftUI

// MARK: - Run card

/// A task graph on its reply: status, progress, the dependency diagram,
/// usage, and Stop or Resume. Plan text comes from the model, so it is shown
/// as plain text, never as Markdown or links.
struct GraphRunCard: View {
    let record: MobileTaskGraphRecord
    let model: MobileAppModel
    @State private var showSteps = false

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            header
            if !record.nodes.isEmpty {
                ProgressView(value: Double(record.verifiedCount), total: Double(max(record.nodes.count, 1)))
                    .tint(tint)
                    .accessibilityLabel("Steps verified")
                    .accessibilityValue("\(record.verifiedCount) of \(record.nodes.count)")
                Text("\(record.verifiedCount) of \(record.nodes.count) steps verified")
                    .font(.footnote)
                    .foregroundStyle(.secondary)
                TaskGraphDiagram(nodes: record.nodes, activeNode: record.activeNode)
            }
            if record.phase != .planning && record.phase != .review || record.used.modelRequests > 0 {
                Divider()
                TaskGraphUsageGrid(record: record)
            }
            if !record.outcome.isEmpty {
                Text(record.outcome)
                    .font(.caption)
                    .foregroundStyle(outcomeStyle)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if !record.nodes.isEmpty {
                DisclosureGroup(isExpanded: $showSteps) {
                    TaskGraphStepList(nodes: record.nodes)
                        .padding(.top, 6)
                } label: {
                    Text("Steps and criteria")
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(.secondary)
                }
                .tint(.secondary)
            }
            if record.phase == .running {
                Label("Approved plan · each tool call still asks as usual", systemImage: "checkmark.shield")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            actions
        }
        .padding(12)
        .background(Theme.raisedSurface, in: RoundedRectangle(cornerRadius: 16, style: .continuous))
        .accessibilityElement(children: .contain)
        .accessibilityLabel("Task graph")
    }

    private var header: some View {
        HStack(alignment: .top, spacing: 10) {
            IconTile(systemName: "point.3.connected.trianglepath.dotted", tint: tint, size: 30)
            VStack(alignment: .leading, spacing: 2) {
                Text("Task graph")
                    .font(.subheadline.weight(.semibold))
                Text(record.goal)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .lineLimit(2)
            }
            Spacer(minLength: 8)
            Text(statusTitle)
                .font(.caption.weight(.semibold))
                .padding(.horizontal, 8)
                .padding(.vertical, 3)
                .foregroundStyle(tint)
                .background(tint.opacity(0.14), in: Capsule())
                .accessibilityLabel("Status: \(statusTitle)")
        }
    }

    @ViewBuilder private var actions: some View {
        if record.phase == .running || record.phase == .planning, model.graphIsActive {
            Button(role: .destructive) {
                model.cancelGraph()
            } label: {
                Text("Stop Task Graph").frame(maxWidth: .infinity)
            }
            .buttonStyle(.bordered)
            .tint(Theme.danger)
        } else if record.phase == .interrupted, model.graph.policy.enabled, model.graph.review == nil, !model.isGenerating {
            Button {
                model.resumeGraph(id: record.graphID)
            } label: {
                Text("Review and Resume…").frame(maxWidth: .infinity)
            }
            .buttonStyle(.bordered)
        }
    }

    private var statusTitle: String {
        switch record.phase {
        case .planning: "Planning"
        case .review: "In review"
        case .running: "Running"
        case .finished: record.complete ? "Verified" : "Incomplete"
        case .cancelled: "Stopped"
        case .interrupted: "Interrupted"
        case .failed: "Failed"
        }
    }

    private var tint: Color {
        switch record.phase {
        case .planning, .review, .running: Theme.accent
        case .finished: record.complete ? Theme.success : Theme.warning
        case .cancelled: .secondary
        case .interrupted, .failed: Theme.warning
        }
    }

    private var outcomeStyle: Color {
        record.phase == .finished && record.complete ? Theme.success : (record.phase == .cancelled ? .secondary : Theme.warning)
    }
}

/// Requests, tokens, tool calls and time against their limits.
struct TaskGraphUsageGrid: View {
    let record: MobileTaskGraphRecord

    var body: some View {
        Grid(alignment: .leading, horizontalSpacing: 24, verticalSpacing: 10) {
            GridRow {
                metric("Model requests", "\(record.used.modelRequests) / \(record.budget.modelRequests)")
                metric("Tool calls", "\(record.used.toolCalls) / \(record.budget.toolCalls)")
            }
            GridRow {
                metric(record.usageEstimated ? "Tokens (≈ estimated)" : "Tokens", "\(record.used.tokens.formatted()) / \(record.budget.tokens.formatted())")
                if let startedAt = record.startedAt {
                    TimelineView(.periodic(from: .now, by: 1)) { context in
                        metric("Elapsed", Self.duration(record.elapsed + context.date.timeIntervalSince(startedAt)))
                    }
                } else {
                    metric("Elapsed", Self.duration(record.elapsed))
                }
            }
        }
    }

    private func metric(_ title: String, _ value: String) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(title).font(.caption).foregroundStyle(.secondary)
            Text(value).font(.subheadline.weight(.semibold)).monospacedDigit()
        }
        .accessibilityElement(children: .combine)
    }

    static func duration(_ seconds: TimeInterval) -> String {
        let total = max(0, Int(seconds))
        return String(format: "%02d:%02d", total / 60, total % 60)
    }
}

// MARK: - Diagram

/// Steps in layers by dependency depth, with connectors to the steps they
/// depend on. Drawn with SwiftUI shapes; VoiceOver reads the step list
/// instead of the drawing.
struct TaskGraphDiagram: View {
    let nodes: [MobileTaskGraphRecord.Node]
    let activeNode: String?
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize

    private var layers: [[MobileTaskGraphRecord.Node]] {
        var depth: [String: Int] = [:]
        for node in nodes {
            depth[node.id] = (node.dependsOn.compactMap { depth[$0] }.max() ?? 0) + 1
        }
        let maxDepth = depth.values.max() ?? 0
        guard maxDepth > 0 else { return [] }
        return (1...maxDepth).map { level in nodes.filter { depth[$0.id] == level } }
    }

    var body: some View {
        if dynamicTypeSize.isAccessibilitySize || layers.contains(where: { $0.count > 3 }) {
            // Large text or wide layers: the list reads better than boxes.
            TaskGraphStepList(nodes: nodes, compact: true)
        } else {
            VStack(spacing: 18) {
                ForEach(Array(layers.enumerated()), id: \.offset) { _, layer in
                    HStack(spacing: 10) {
                        ForEach(layer, id: \.id) { node in
                            TaskGraphNodeBox(node: node, isActive: node.id == activeNode)
                                .anchorPreference(key: NodeAnchorKey.self, value: .bounds) { [node.id: $0] }
                        }
                    }
                }
            }
            .frame(maxWidth: .infinity)
            .overlayPreferenceValue(NodeAnchorKey.self) { anchors in
                GeometryReader { proxy in
                    Path { path in
                        for node in nodes {
                            guard let to = anchors[node.id].map({ proxy[$0] }) else { continue }
                            for dependency in node.dependsOn {
                                guard let from = anchors[dependency].map({ proxy[$0] }) else { continue }
                                let start = CGPoint(x: from.midX, y: from.maxY)
                                let end = CGPoint(x: to.midX, y: to.minY)
                                let middle = (start.y + end.y) / 2
                                path.move(to: start)
                                path.addLine(to: CGPoint(x: start.x, y: middle))
                                path.addLine(to: CGPoint(x: end.x, y: middle))
                                path.addLine(to: end)
                            }
                        }
                    }
                    .stroke(Color.secondary.opacity(0.5), lineWidth: 1)
                }
                .allowsHitTesting(false)
            }
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(accessibilitySummary)
        }
    }

    private var accessibilitySummary: String {
        nodes.map { node in
            let after = node.dependsOn.isEmpty ? "" : ", after \(node.dependsOn.joined(separator: " and "))"
            return "Step \(node.id): \(node.state.label)\(after)"
        }.joined(separator: ". ")
    }
}

private struct NodeAnchorKey: PreferenceKey {
    static let defaultValue: [String: Anchor<CGRect>] = [:]
    static func reduce(value: inout [String: Anchor<CGRect>], nextValue: () -> [String: Anchor<CGRect>]) {
        value.merge(nextValue()) { $1 }
    }
}

private struct TaskGraphNodeBox: View {
    let node: MobileTaskGraphRecord.Node
    let isActive: Bool

    var body: some View {
        VStack(spacing: 3) {
            Text(node.objective)
                .font(.caption.weight(.semibold))
                .lineLimit(2)
                .multilineTextAlignment(.center)
            Label(node.state.label, systemImage: TaskGraphStyle.symbol(node.state))
                .font(.caption2)
                .foregroundStyle(TaskGraphStyle.color(node.state))
            Text("Step \(node.id)")
                .font(.caption2)
                .foregroundStyle(.secondary)
        }
        .padding(.horizontal, 8)
        .padding(.vertical, 7)
        .frame(maxWidth: 170)
        .background(TaskGraphStyle.color(node.state).opacity(0.10), in: RoundedRectangle(cornerRadius: 10, style: .continuous))
        .overlay {
            RoundedRectangle(cornerRadius: 10, style: .continuous)
                .strokeBorder(TaskGraphStyle.color(node.state).opacity(isActive ? 0.9 : 0.5), lineWidth: isActive ? 2 : 1)
        }
    }
}

enum TaskGraphStyle {
    static func color(_ state: TaskGraphNodeState) -> Color {
        switch state {
        case .succeeded: Theme.success
        case .running, .verifying: Theme.accent
        case .pending: .secondary
        case .cancelled: .secondary
        case .failed, .budgetExhausted: Theme.danger
        case .blocked, .waitingForInput, .interrupted, .verificationUnavailable: Theme.warning
        }
    }

    static func symbol(_ state: TaskGraphNodeState) -> String {
        switch state {
        case .succeeded: "checkmark.circle.fill"
        case .running: "arrow.triangle.2.circlepath"
        case .verifying: "checklist"
        case .pending: "circle"
        case .failed: "xmark.circle.fill"
        case .blocked: "lock.fill"
        case .waitingForInput: "questionmark.circle"
        case .cancelled: "stop.circle"
        case .interrupted: "exclamationmark.triangle.fill"
        case .budgetExhausted: "gauge.with.dots.needle.100percent"
        case .verificationUnavailable: "questionmark.diamond"
        }
    }

    static func effect(_ effect: TaskGraphEffect) -> String {
        switch effect {
        case .read: "Reads only"
        case .write: "Can change saved memories"
        case .external: "Contacts external services"
        }
    }

    static func assessment(_ status: TaskGraphAssessmentStatus) -> (String, Color) {
        switch status {
        case .satisfied: ("checkmark.circle.fill", Theme.success)
        case .failed: ("xmark.circle.fill", Theme.danger)
        case .pending: ("circle", .secondary)
        case .notApplicable: ("minus.circle", .secondary)
        }
    }
}

/// Each step with its dependencies, tools, criteria and verdicts. The
/// accessible form of the diagram, and the detail view.
struct TaskGraphStepList: View {
    let nodes: [MobileTaskGraphRecord.Node]
    var compact = false

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            ForEach(nodes, id: \.id) { node in
                VStack(alignment: .leading, spacing: 4) {
                    HStack(alignment: .firstTextBaseline) {
                        Label(node.id, systemImage: TaskGraphStyle.symbol(node.state))
                            .font(.footnote.weight(.semibold))
                            .foregroundStyle(TaskGraphStyle.color(node.state))
                        Spacer()
                        Text(node.state.label + (node.attempts > 1 ? " · attempt \(node.attempts)" : ""))
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                    Text(node.objective).font(.footnote)
                    if !node.dependsOn.isEmpty {
                        Text("After: " + node.dependsOn.joined(separator: ", ")).font(.caption).foregroundStyle(.secondary)
                    }
                    if !compact {
                        Text((node.tools.isEmpty ? "No tools" : "Tools: " + node.tools.joined(separator: ", ")) + " · " + TaskGraphStyle.effect(node.effect) + (node.optional ? " · optional" : ""))
                            .font(.caption)
                            .foregroundStyle(.secondary)
                        ForEach(Array(node.criteria.enumerated()), id: \.offset) { index, criterion in
                            let verdict = node.assessments.first { $0.criterion == index + 1 }
                            let (symbol, color) = verdict.map { TaskGraphStyle.assessment($0.status) } ?? ("circle", Color.secondary)
                            Label {
                                Text(criterion + (node.conditional.contains(index + 1) ? " (conditional)" : "")
                                     + (verdict.map { $0.note.isEmpty ? "" : " — \($0.note)" } ?? ""))
                                    .font(.caption)
                            } icon: {
                                Image(systemName: symbol).foregroundStyle(color)
                            }
                        }
                        if !node.reason.isEmpty {
                            Text(node.reason).font(.caption).foregroundStyle(Theme.warning)
                        }
                    }
                }
                .accessibilityElement(children: .combine)
            }
        }
    }
}

// MARK: - Review

/// The plan under review, above the composer. Nothing runs before Approve;
/// Approve and Cancel are the same operations as /graph approve and cancel.
struct TaskGraphReviewPanel: View {
    let review: TaskGraphReview
    let model: MobileAppModel
    @Environment(\.verticalSizeClass) private var verticalSizeClass

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: 10) {
                IconTile(systemName: "point.3.connected.trianglepath.dotted", tint: Theme.accent, size: 30)
                VStack(alignment: .leading, spacing: 1) {
                    Text(review.checkpoint == nil ? "Review the task graph" : "Resume the task graph")
                        .font(.headline)
                    Text("Nothing runs until you approve.")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
            }
            ScrollView {
                VStack(alignment: .leading, spacing: 10) {
                    Text(review.graph.goal).font(.footnote)
                    TaskGraphStepList(nodes: MobileAppModel.recordNodes(review.graph, run: nil).map { node in
                        var shown = node
                        if let saved = review.checkpoint?.nodes[node.id] { shown.state = saved.state; shown.reason = saved.reason; shown.attempts = saved.attempts }
                        return shown
                    })
                    let budget = review.graph.nodes.reduce(TaskGraphUsage.zero) { $0 + $1.limits }
                    Text("At most \(budget.modelRequests) model requests, \(budget.tokens.formatted()) tokens and \(budget.toolCalls) tool calls for the steps, within the graph's limits.")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    if review.contactsExternal {
                        Label("Some steps can contact external services (web or MCP).", systemImage: "network")
                            .font(.caption)
                            .foregroundStyle(Theme.warning)
                    }
                    if review.mayChange {
                        Label("Some steps can change something. They are never retried automatically.", systemImage: "exclamationmark.triangle")
                            .font(.caption)
                            .foregroundStyle(Theme.warning)
                    }
                    Label("Approving runs the plan only: every tool call still asks for approval as usual.", systemImage: "checkmark.shield")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                    Text("Plan digest: \(review.shortDigest)")
                        .font(.caption.monospaced())
                        .foregroundStyle(.secondary)
                        .textSelection(.enabled)
                }
            }
            .frame(maxHeight: verticalSizeClass == .compact ? 140 : 280)
            HStack {
                Button("Cancel", role: .cancel) { model.cancelGraph() }
                    .buttonStyle(.bordered)
                Spacer()
                Button(review.checkpoint == nil ? "Approve and Run" : "Approve and Resume") {
                    model.approveGraph(digest: review.digest)
                }
                .buttonStyle(AccentButtonStyle())
                .disabled(model.isGenerating)
            }
        }
        .padding()
        .background(Theme.accent.opacity(0.08))
    }
}

/// The result of a /graph command, dismissible.
struct TaskGraphNoticeView: View {
    let text: String
    let dismiss: () -> Void

    var body: some View {
        HStack(alignment: .top, spacing: 8) {
            Image(systemName: "point.3.connected.trianglepath.dotted").foregroundStyle(Theme.accent)
            Text(text).font(.footnote).frame(maxWidth: .infinity, alignment: .leading)
            Button("Dismiss", systemImage: "xmark", action: dismiss)
                .labelStyle(.iconOnly)
                .buttonStyle(.plain)
                .foregroundStyle(.secondary)
        }
        .padding(.horizontal)
        .padding(.vertical, 8)
        .background(Theme.accent.opacity(0.06))
    }
}

// MARK: - Mode selector

/// Chat, Agent or Graph for the next message. Graph is listed only while
/// Task Graphs are on in Settings.
struct ExecutionModeSelector: View {
    let model: MobileAppModel

    var body: some View {
        Picker("Mode", selection: Binding(
            get: { model.executionMode },
            set: { model.setExecutionMode($0) }
        )) {
            Label("Chat", systemImage: "bubble.left").tag(MobileExecutionMode.chat)
            Label("Agent", systemImage: "infinity").tag(MobileExecutionMode.agent)
            Label("Graph", systemImage: "point.3.connected.trianglepath.dotted").tag(MobileExecutionMode.graph)
        }
        .pickerStyle(.segmented)
        .accessibilityHint("Chat answers directly, Agent plans and checks its answer, Graph proposes a multi-step plan for your approval")
    }
}

// MARK: - Settings

struct TaskGraphSettingsScreen: View {
    let model: MobileAppModel

    private var policy: TaskGraphPolicy { model.graph.policy }

    private func binding<Value>(_ keyPath: WritableKeyPath<TaskGraphPolicy, Value>) -> Binding<Value> {
        Binding(
            get: { model.graph.policy[keyPath: keyPath] },
            set: { value in
                var updated = model.graph.policy
                updated[keyPath: keyPath] = value
                model.updateGraphPolicy(updated)
            }
        )
    }

    var body: some View {
        Form {
            Section {
                Toggle(isOn: binding(\.enabled)) {
                    Label { Text("Task Graphs") } icon: { IconTile(systemName: "point.3.connected.trianglepath.dotted", tint: Theme.accent, size: 30) }
                }
            } footer: {
                Text("Experimental. With Graph chosen in the composer, a task is split into a few steps that run one at a time, each checked by a separate request. You review and approve every plan first, and every tool call still asks as usual. Turning this on sends nothing by itself.")
            }
            if policy.enabled {
                Section {
                    Stepper("Steps: up to \(policy.maxNodes)", value: binding(\.maxNodes), in: TaskGraphPolicy.nodeRange)
                    Stepper("Model requests: \(policy.maxModelRequests)", value: binding(\.maxModelRequests), in: TaskGraphPolicy.requestRange, step: 4)
                    Stepper("Tokens: \(policy.maxTokens.formatted())", value: binding(\.maxTokens), in: TaskGraphPolicy.tokenRange, step: 8_000)
                    Stepper("Tool calls: \(policy.maxToolCalls)", value: binding(\.maxToolCalls), in: TaskGraphPolicy.toolCallRange, step: 4)
                    Stepper("Time: \(policy.maxMinutes) min", value: binding(\.maxMinutes), in: TaskGraphPolicy.minuteRange)
                    Stepper("Planning time: \(policy.plannerTimeoutSeconds) s", value: binding(\.plannerTimeoutSeconds), in: TaskGraphPolicy.plannerTimeoutRange, step: 30)
                    Stepper("Read-only step attempts: \(policy.maxReadAttempts)", value: binding(\.maxReadAttempts), in: TaskGraphPolicy.readAttemptRange)
                } header: {
                    Text("Limits per graph")
                } footer: {
                    Text("Planning and every step share these limits; each step gets an even share and every request reserves a full reply first, so a plan too large for them is refused. Steps run one at a time. Only steps that read are retried; a step that can change something never runs twice on its own.")
                }
                Section {
                    Toggle("Save Checkpoints", isOn: binding(\.persistCheckpoints))
                } footer: {
                    Text("Saves the plan, step states and usage of the latest graph in each chat on this device, so an interrupted graph can be reviewed and resumed after the app closes. Step results are never saved. Checkpoints are deleted with their chat.")
                }
                Section {
                    Button("Restore Defaults") { model.updateGraphPolicy(policy.restoringDefaults()) }
                }
            }
        }
        .themedBackground()
        .navigationTitle("Task Graphs")
    }
}
