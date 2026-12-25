import SwiftUI
import PhotosUI
import UIKit
import UniformTypeIdentifiers

struct ContentView: View {
    #if DEBUG
    @State private var model = LocalUITestSupport.model() ?? MobileAppModel()
    #else
    @State private var model = MobileAppModel()
    #endif
    @Environment(\.scenePhase) private var scenePhase
    @AppStorage("iosAppearanceMode") private var appearanceMode = MobileAppearanceMode.system.rawValue

    var body: some View {
        TabView {
            Tab("Chats", systemImage: "bubble.left.and.bubble.right") {
                ChatListScreen(model: model)
            }
            Tab("Providers", systemImage: "server.rack") {
                ProviderListScreen(model: model)
            }
            Tab("Settings", systemImage: "gearshape") {
                SettingsScreen(model: model, appearanceMode: $appearanceMode)
            }
        }
        .tint(Theme.accent)
        // The chat retention guardrail runs when the app opens and whenever
        // it returns to the foreground (iOS gives no reliable background run).
        .onChange(of: scenePhase, initial: true) { _, phase in
            if phase == .active {
                model.sceneDidBecomeActive()
                model.applyRetention()
            }
            if phase == .inactive { model.localSceneWillResignActive() }
            if phase == .background { model.sceneDidEnterBackground() }
        }
        .preferredColorScheme(MobileAppearanceMode(rawValue: appearanceMode)?.colorScheme)
        .alert("Something went wrong", isPresented: Binding(
            get: { model.errorMessage != nil },
            set: { if !$0 { model.errorMessage = nil } }
        )) {
            Button("OK") { model.errorMessage = nil }
        } message: {
            Text(model.errorMessage ?? "")
        }
    }
}

private enum MobileAppearanceMode: String, CaseIterable, Identifiable {
    case system
    case light
    case dark

    var id: String { rawValue }

    var title: LocalizedStringResource {
        switch self {
        case .system: "System"
        case .light: "Light"
        case .dark: "Dark"
        }
    }

    var icon: String {
        switch self {
        case .system: "circle.lefthalf.filled"
        case .light: "sun.max"
        case .dark: "moon"
        }
    }

    var colorScheme: ColorScheme? {
        switch self {
        case .system: nil
        case .light: .light
        case .dark: .dark
        }
    }
}

private struct SettingsScreen: View {
    let model: MobileAppModel
    @Binding var appearanceMode: String
    @State private var retention = ChatRetentionPolicy.load()
    @State private var pendingRetention: PendingRetentionChange?
    @AppStorage(MobileToolApprovalMode.storageKey) private var approvalMode = MobileToolApprovalMode.always.rawValue
    @AppStorage(MobileMemoryStore.enabledKey) private var memoryEnabled = true
    @AppStorage(AgentPolicy.passesKey) private var agentPasses = AgentPolicy.defaultPasses
    @State private var memoryCount = 0

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    Picker("Appearance", selection: $appearanceMode) {
                        ForEach(MobileAppearanceMode.allCases) { mode in
                            Label(mode.title, systemImage: mode.icon)
                                .tag(mode.rawValue)
                        }
                    }
                    .pickerStyle(.segmented)
                } header: {
                    Text("Appearance")
                } footer: {
                    Text("System follows the appearance selected in iOS Settings.")
                }

                Section {
                    Picker(selection: $approvalMode) {
                        ForEach(MobileToolApprovalMode.allCases) { mode in
                            Text(mode.title).tag(mode.rawValue)
                        }
                    } label: {
                        Label { Text("Approval") } icon: { IconTile(systemName: "checkmark.shield.fill", tint: Theme.warning, size: 30) }
                    }
                    NavigationLink {
                        MCPServerListScreen(controller: model.mcp)
                    } label: {
                        Label { Text("MCP Servers") } icon: { IconTile(systemName: "server.rack", tint: Theme.accent, size: 30) }
                    }
                } header: {
                    Text("Tools")
                } footer: {
                    Text(approvalFooter)
                }

                Section {
                    Stepper(value: $agentPasses, in: AgentPolicy.passRange) {
                        Label { Text("Passes: \(agentPasses)") } icon: { IconTile(systemName: "infinity", tint: Theme.accent, size: 30) }
                    }
                    NavigationLink {
                        TaskGraphSettingsScreen(model: model)
                    } label: {
                        LabeledContent {
                            Text(model.graph.policy.enabled ? "On" : "Off")
                        } label: {
                            Label { Text("Task Graphs") } icon: { IconTile(systemName: "point.3.connected.trianglepath.dotted", tint: Theme.accent, size: 30) }
                        }
                    }
                } header: {
                    Text("Agent")
                } footer: {
                    Text("With ∞ on, the agent first writes down what a complete answer must contain, then works and checks its answer against that list. Each pass that falls short is sent back with what is missing, up to this many passes. Tool approvals still apply.")
                }

                Section {
                    Picker(selection: retentionDays) {
                        ForEach(ChatRetentionPolicy.dayOptions, id: \.self) { days in
                            Text(ChatRetentionPolicy.periodTitle(days)).tag(days)
                        }
                    } label: {
                        Label { Text("Keep Chats For") } icon: { IconTile(systemName: "clock.arrow.circlepath", tint: Theme.accent, size: 30) }
                    }
                    if retention.days != nil {
                        Picker(selection: retentionAction) {
                            ForEach(ChatRetentionPolicy.Action.allCases) { action in
                                Text(action.title).tag(action)
                            }
                        } label: {
                            Label { Text("Then") } icon: {
                                IconTile(
                                    systemName: retention.action == .delete ? "trash.fill" : "archivebox.fill",
                                    tint: retention.action == .delete ? Theme.danger : Theme.warning,
                                    size: 30
                                )
                            }
                        }
                    }
                } header: {
                    Text("Chat Retention")
                } footer: {
                    Text(retentionFooter)
                }

                Section {
                    Toggle(isOn: $memoryEnabled) {
                        Label { Text("Use Memory") } icon: { IconTile(systemName: "brain.head.profile", tint: Theme.accent, size: 30) }
                    }
                    NavigationLink {
                        MemoryListScreen()
                    } label: {
                        LabeledContent {
                            Text("\(memoryCount)")
                        } label: {
                            Label { Text("Saved Memories") } icon: { IconTile(systemName: "tray.full.fill", tint: Theme.success, size: 30) }
                        }
                    }
                } header: {
                    Text("Memory")
                } footer: {
                    Text("When on, every chat sees your saved memories, and the assistant can offer to save or forget one. When off, nothing is shared or saved. Memories stay on this device.")
                }
            }
            .themedBackground()
            .navigationTitle("Settings")
            .confirmationDialog(
                pendingRetention?.title ?? "",
                isPresented: Binding(
                    get: { pendingRetention != nil },
                    set: { if !$0 { pendingRetention = nil } }
                ),
                titleVisibility: .visible,
                presenting: pendingRetention
            ) { change in
                Button(change.confirmTitle, role: change.decision.delete.isEmpty ? nil : .destructive) {
                    commit(change.policy)
                    pendingRetention = nil
                }
                Button("Cancel", role: .cancel) { pendingRetention = nil }
            } message: { change in
                Text(change.message)
            }
            .task { memoryCount = await MobileMemoryStore.shared.entries().count }
            .onAppear {
                Task { memoryCount = await MobileMemoryStore.shared.entries().count }
            }
        }
    }

    private var retentionDays: Binding<Int> {
        Binding(
            get: { retention.days ?? 0 },
            set: { propose(ChatRetentionPolicy(days: $0 > 0 ? $0 : nil, action: retention.action)) }
        )
    }

    private var retentionAction: Binding<ChatRetentionPolicy.Action> {
        Binding(
            get: { retention.action },
            set: { propose(ChatRetentionPolicy(days: retention.days, action: $0)) }
        )
    }

    /// Saves a new policy, but first asks when it would archive or delete
    /// existing chats right away.
    private func propose(_ policy: ChatRetentionPolicy) {
        let preview = model.retentionPreview(policy)
        if preview.isEmpty {
            commit(policy)
        } else {
            pendingRetention = PendingRetentionChange(policy: policy, decision: preview)
        }
    }

    private func commit(_ policy: ChatRetentionPolicy) {
        retention = policy
        policy.save()
        model.applyRetention(policy)
    }

    private var retentionFooter: String {
        guard let days = retention.days else {
            return "Chats are kept until you delete them."
        }
        let period = ChatRetentionPolicy.periodTitle(days)
        switch retention.action {
        case .archive:
            return "Chats with no activity for \(period) move to Archived (top left of Chats), where you can restore them. Pinned chats, the open chat and a chat that is replying are never touched. Checked when the app opens."
        case .delete:
            return "Chats with no activity for \(period) are permanently deleted, with their attachments and extracted text, including archived chats. Pinned chats, the open chat and a chat that is replying are never touched. Checked when the app opens."
        }
    }

    private var approvalFooter: String {
        switch MobileToolApprovalMode(rawValue: approvalMode) ?? .always {
        case .always:
            "Web research, search and fetch, and memory changes ask before running."
        case .memoryChanges:
            "Web research, search and fetch run without asking. Saving or forgetting a memory still asks."
        case .never:
            "Nothing asks. A web page the model reads could steer it into fetching a URL that carries your chat or memories elsewhere, so use this only with sources you trust."
        }
    }
}

private struct MemoryListScreen: View {
    @State private var entries: [MobileMemoryStore.Entry] = []
    @State private var confirmDeleteAll = false

    var body: some View {
        List {
            if entries.isEmpty {
                ContentUnavailableView(
                    "No Memories",
                    systemImage: "brain",
                    description: Text("Ask the assistant to remember something, for example \u{201C}Remember that I prefer metric units.\u{201D}")
                )
            }
            ForEach(entries.reversed()) { entry in
                VStack(alignment: .leading, spacing: 4) {
                    Text(entry.text)
                    if let createdAt = entry.createdAt {
                        Text(createdAt, format: .dateTime.day().month().year())
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                }
                .swipeActions {
                    Button("Delete", role: .destructive) {
                        Task {
                            await MobileMemoryStore.shared.delete(entry.id)
                            await reload()
                        }
                    }
                }
            }
        }
        .themedBackground()
        .navigationTitle("Saved Memories")
        .toolbar {
            Button("Delete All", role: .destructive) { confirmDeleteAll = true }
                .disabled(entries.isEmpty)
        }
        .confirmationDialog("Delete all saved memories?", isPresented: $confirmDeleteAll, titleVisibility: .visible) {
            Button("Delete All", role: .destructive) {
                Task {
                    await MobileMemoryStore.shared.deleteAll()
                    await reload()
                }
            }
        }
        .task { await reload() }
    }

    private func reload() async {
        entries = await MobileMemoryStore.shared.entries()
    }
}

private struct ChatListScreen: View {
    let model: MobileAppModel
    @State private var path: [UUID] = []
    @State private var renaming: UUID?
    @State private var deleting: UUID?
    @State private var showsModels = false

    var body: some View {
        NavigationStack(path: $path) {
            Group {
                if model.profiles.isEmpty, model.activeLocalModel == nil, model.listedConversations.isEmpty {
                    ContentUnavailableView {
                        Label("Choose a Model", systemImage: "iphone")
                    } description: {
                        Text("Chat on this device without a server or an account, or connect a server you run.")
                    } actions: {
                        Button("On This Device", systemImage: "iphone") { showsModels = true }
                            .buttonStyle(AccentButtonStyle())
                        Button("Add a Server", systemImage: "server.rack") { _ = model.addProfile() }
                    }
                } else if model.listedConversations.isEmpty {
                    ContentUnavailableView {
                        Label("No Chats", systemImage: "bubble.left.and.bubble.right")
                    } description: {
                        Text("Chats and tool activity stay on this device.")
                    } actions: {
                        Button("New Chat", systemImage: "square.and.pencil", action: startNewChat)
                            .buttonStyle(AccentButtonStyle())
                    }
                } else {
                    List {
                        if let notice = model.retentionNotice {
                            RetentionNoticeRow(text: notice) { model.dismissRetentionNotice() }
                                .listRowBackground(Color.clear)
                                .listRowSeparator(.hidden)
                                .listRowInsets(EdgeInsets(top: 4, leading: 16, bottom: 4, trailing: 16))
                        }
                        ForEach(model.listedConversations) { conversation in
                            ConversationRow(
                                conversation: conversation,
                                provider: model.profile(for: conversation),
                                isGenerating: model.generatingConversationID == conversation.id
                            )
                            .contentShape(Rectangle())
                            .onTapGesture { path = [conversation.id] }
                            .accessibilityAddTraits(.isButton)
                            .listRowBackground(Color.clear)
                            .listRowSeparator(.hidden)
                            .listRowInsets(EdgeInsets(top: 6, leading: 16, bottom: 6, trailing: 16))
                            .swipeActions {
                                Button("Delete", systemImage: "trash", role: .destructive) {
                                    deleting = conversation.id
                                }
                                Button("Archive", systemImage: "archivebox") {
                                    model.archiveConversation(conversation.id)
                                }
                                .tint(Theme.warning)
                            }
                            .swipeActions(edge: .leading) {
                                let pinned = conversation.isPinned == true
                                Button(pinned ? "Unpin" : "Pin", systemImage: pinned ? "pin.slash" : "pin") {
                                    model.setPinned(conversation.id, !pinned)
                                }
                                .tint(Theme.accent)
                            }
                            .contextMenu {
                                let pinned = conversation.isPinned == true
                                Button(pinned ? "Unpin" : "Pin (Never Archive)", systemImage: pinned ? "pin.slash" : "pin") {
                                    model.setPinned(conversation.id, !pinned)
                                }
                                Button("Rename", systemImage: "pencil") { renaming = conversation.id }
                                Button("Archive", systemImage: "archivebox") { model.archiveConversation(conversation.id) }
                                Button("Delete", systemImage: "trash", role: .destructive) {
                                    deleting = conversation.id
                                }
                            }
                        }
                    }
                    .listStyle(.plain)
                }
            }
            .themedBackground()
            .navigationTitle("Chats")
            .chatsSubtitle()
            .toolbar {
                ToolbarItem(placement: .topBarLeading) {
                    if !model.archivedConversations.isEmpty {
                        NavigationLink {
                            ArchivedChatsScreen(model: model) { id in path = [id] }
                        } label: {
                            Label("Archived (\(model.archivedConversations.count))", systemImage: "archivebox")
                        }
                    }
                }
                ToolbarItem(placement: .topBarTrailing) {
                    Button("New Chat", systemImage: "square.and.pencil", action: startNewChat)
                        .disabled(model.profiles.isEmpty && model.activeLocalModel == nil)
                }
            }
            .sheet(isPresented: $showsModels) {
                NavigationStack {
                    ManageModelsScreen(model: model)
                        .toolbar { Button("Done") { showsModels = false } }
                }
            }
            .navigationDestination(for: UUID.self) { id in
                ChatScreen(model: model, conversationID: id) {
                    path.removeAll { $0 == id }
                }
            }
            .onChange(of: path) { _, newPath in
                if newPath.isEmpty { model.discardEmptyConversations() }
            }
            .renameConversationAlert(model: model, conversationID: $renaming)
            .deleteConversationConfirmation(model: model, conversationID: $deleting)
            .sheet(item: Binding(
                get: { model.pendingToolApproval },
                set: { if $0 == nil { model.resolveApproval(false) } }
            )) { approval in
                ToolApprovalView(approval: approval, model: model)
                    .presentationDetents([.medium])
                    .interactiveDismissDisabled()
            }
        }
    }

    private func startNewChat() {
        path = [model.newConversation()]
    }
}

/// A settings change waiting for confirmation, with what it would do now.
private struct PendingRetentionChange {
    let policy: ChatRetentionPolicy
    let decision: ChatRetentionDecision

    private var count: Int { decision.archive.count + decision.delete.count }
    private var chats: String { count == 1 ? "1 chat" : "\(count) chats" }

    var title: String {
        decision.delete.isEmpty ? "Archive \(chats) now?" : "Delete \(chats) now?"
    }

    var confirmTitle: String {
        decision.delete.isEmpty ? "Archive \(chats)" : "Delete \(chats)"
    }

    var message: String {
        let period = policy.days.map { ChatRetentionPolicy.periodTitle($0) } ?? ""
        return decision.delete.isEmpty
            ? "\(chats.capitalized) had no activity for \(period). You can restore archived chats from Archived."
            : "\(chats.capitalized) had no activity for \(period). They are permanently deleted with their attachments. This cannot be undone."
    }
}

/// The result of the last retention run, dismissible.
private struct RetentionNoticeRow: View {
    let text: String
    let dismiss: () -> Void

    var body: some View {
        HStack(spacing: 10) {
            IconTile(systemName: "clock.arrow.circlepath", tint: Theme.accent, size: 30)
            Text(text)
                .font(.footnote)
                .foregroundStyle(.secondary)
            Spacer(minLength: 0)
            Button("Dismiss", systemImage: "xmark", action: dismiss)
                .labelStyle(.iconOnly)
                .foregroundStyle(.secondary)
                .buttonStyle(.borderless)
        }
        .padding(12)
        .themedCard(radius: 16)
    }
}

/// Archived chats: restore (which reopens the chat) or delete.
private struct ArchivedChatsScreen: View {
    let model: MobileAppModel
    let open: (UUID) -> Void
    @State private var confirmDeleteAll = false
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        List {
            if model.archivedConversations.isEmpty {
                ContentUnavailableView("No Archived Chats", systemImage: "archivebox")
                    .listRowBackground(Color.clear)
            }
            ForEach(model.archivedConversations) { conversation in
                ConversationRow(conversation: conversation, provider: model.profile(for: conversation), isGenerating: false)
                    .overlay(alignment: .bottomTrailing) {
                        if let archivedAt = conversation.archivedAt {
                            Text("Archived \(archivedAt.formatted(.relative(presentation: .named)))")
                                .font(.caption2)
                                .foregroundStyle(.tertiary)
                                .padding(12)
                        }
                    }
                    .contentShape(Rectangle())
                    .onTapGesture {
                        model.restoreConversation(conversation.id)
                        open(conversation.id)
                    }
                    .accessibilityAddTraits(.isButton)
                    .accessibilityHint("Restores and opens this chat")
                    .listRowBackground(Color.clear)
                    .listRowSeparator(.hidden)
                    .listRowInsets(EdgeInsets(top: 6, leading: 16, bottom: 6, trailing: 16))
                    .swipeActions {
                        Button("Delete", systemImage: "trash", role: .destructive) {
                            model.deleteConversation(conversation.id)
                        }
                        Button("Restore", systemImage: "arrow.uturn.backward") {
                            model.restoreConversation(conversation.id)
                        }
                        .tint(Theme.success)
                    }
            }
        }
        .listStyle(.plain)
        .themedBackground()
        .navigationTitle("Archived")
        .toolbar {
            Button("Delete All", role: .destructive) { confirmDeleteAll = true }
                .disabled(model.archivedConversations.isEmpty)
        }
        .confirmationDialog("Delete all archived chats?", isPresented: $confirmDeleteAll, titleVisibility: .visible) {
            Button("Delete All", role: .destructive) {
                model.deleteAllArchived()
                dismiss()
            }
        } message: {
            Text("They are permanently deleted with their attachments. This cannot be undone.")
        }
    }
}

private struct ConversationRow: View {
    let conversation: MobileConversation
    let provider: MobileProviderProfile?
    let isGenerating: Bool

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            IconTile(
                systemName: provider.map { Theme.systemImage(for: $0.type) } ?? "bubble.left",
                tint: provider.map { Theme.tint(for: $0.type) } ?? Theme.accent,
                size: 40
            )
            VStack(alignment: .leading, spacing: 4) {
                HStack(alignment: .firstTextBaseline) {
                    if conversation.isPinned == true {
                        Image(systemName: "pin.fill")
                            .font(.caption)
                            .foregroundStyle(Theme.accent)
                            .accessibilityLabel("Pinned")
                    }
                    Text(conversation.title)
                        .font(.headline)
                        .lineLimit(1)
                    Spacer()
                    if isGenerating {
                        ProgressView()
                            .controlSize(.small)
                            .tint(Theme.accent)
                    } else {
                        Text(conversation.updatedAt, format: .relative(presentation: .named))
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                }
                if !conversation.preview.isEmpty {
                    Text(conversation.preview)
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                        .lineLimit(2)
                }
                if let binding = conversation.localBinding {
                    Label("\(binding.displayName) \u{00B7} On this device", systemImage: "iphone")
                        .font(.caption.weight(.medium))
                        .foregroundStyle(Theme.accent)
                        .lineLimit(1)
                }
                if let provider {
                    Text(provider.name)
                        .font(.caption.weight(.medium))
                        .foregroundStyle(Theme.tint(for: provider.type))
                        .lineLimit(1)
                }
            }
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .themedCard()
    }
}

private struct ChatScreen: View {
    let model: MobileAppModel
    let conversationID: UUID
    let close: () -> Void
    @FocusState private var composerFocused: Bool
    @Environment(\.verticalSizeClass) private var verticalSizeClass
    @State private var renaming: UUID?
    @State private var deleting: UUID?
    @State private var openSource: DocumentSourceSelection?

    var body: some View {
        VStack(spacing: 0) {
            ChatTranscript(model: model, conversationID: conversationID) { composerFocused = false }
            if let question = model.pendingQuestion, model.generatingConversationID == conversationID {
                UserQuestionView(question: question, model: model)
            }
            if let notice = model.graph.notice {
                TaskGraphNoticeView(text: notice) { model.graph.notice = nil }
            }
            if let review = model.graph.review, review.conversationID == conversationID {
                TaskGraphReviewPanel(review: review, model: model)
            }
            if !model.currentQueuedMessages.isEmpty {
                QueuedMessagesPanel(model: model)
            }
            if !model.currentDocuments.isEmpty {
                DocumentsPanel(model: model) { document in
                    openSource = DocumentSourceSelection(
                        document: document, chunk: nil, fileURL: model.documents.originalURL(for: document),
                        fullText: document.kind == .image
                            ? model.documents.chunks(for: document).map(\.text).joined(separator: "\n")
                            : nil
                    )
                }
            }
            ChatComposer(model: model, isFocused: $composerFocused)
        }
        .background(Theme.background.ignoresSafeArea())
        // Citation links (llmtui-cite://document/chunk) open the cited
        // passage here; other links open normally.
        .environment(\.openURL, OpenURLAction { url in
            guard let ref = DocumentCitations.ref(from: url) else { return .systemAction }
            if let source = model.source(for: ref, in: conversationID) {
                openSource = DocumentSourceSelection(
                    document: source.document, chunk: source.chunk,
                    fileURL: model.documents.originalURL(for: source.document)
                )
            }
            return .handled
        })
        .sheet(item: $openSource) { selection in
            DocumentSourceView(selection: selection)
        }
        .navigationTitle(model.currentConversation?.title ?? MobileConversation.defaultTitle)
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .principal) {
                Button {
                    renaming = conversationID
                } label: {
                    HStack(spacing: 8) {
                        AssistantStatusView(
                            isWorking: model.isGenerating || model.isDiscoveringModels,
                            hasProblem: model.hasRuntimeProblem
                                || model.currentModelIsMissing
                        )
                        Text(model.currentConversation?.title ?? MobileConversation.defaultTitle)
                            .font(.headline)
                            .lineLimit(1)
                            .foregroundStyle(.primary)
                    }
                }
                .buttonStyle(.plain)
                .accessibilityHint("Renames this chat")
            }
            ToolbarItem(placement: .topBarLeading) {
                ProviderMenu(model: model)
            }
            ToolbarItemGroup(placement: .topBarTrailing) {
                if model.isGenerating {
                    Button("Stop", systemImage: "stop.fill") { model.stop() }
                        .disabled(model.isStoppingLocalReply)
                        .accessibilityValue(model.isStoppingLocalReply ? "Stopping" : "")
                }
                Menu("Chat Options", systemImage: "ellipsis") {
                    if model.currentLocalBinding == nil { MCPChatServerPicker(model: model) }
                    Button("Rename", systemImage: "pencil") { renaming = conversationID }
                    Button("Clear Messages", systemImage: "eraser") { model.clearChat() }
                        .disabled(model.messages.isEmpty)
                    Divider()
                    Button("Delete Chat", systemImage: "trash", role: .destructive) { deleting = conversationID }
                }
            }
        }
        // iPhone landscape: no tab bar in a chat, and no top bar while
        // typing (the composer then shows Stop), so the conversation stays
        // readable above the keyboard. Portrait and iPad keep both.
        .toolbar(verticalSizeClass == .compact ? .hidden : .automatic, for: .tabBar)
        .toolbar(verticalSizeClass == .compact && composerFocused ? .hidden : .automatic, for: .navigationBar)
        .renameConversationAlert(model: model, conversationID: $renaming)
        .deleteConversationConfirmation(model: model, conversationID: $deleting, onDelete: close)
        .onAppear { model.openConversation(conversationID) }
        .alert("Send this chat to a server?", isPresented: Binding(
            get: { model.pendingRemoteMove != nil },
            set: { if !$0 { model.pendingRemoteMove = nil } }
        ), presenting: model.pendingRemoteMove) { _ in
            Button("Use Server") { model.confirmRemoteMove() }
            Button("Keep on This Device", role: .cancel) { model.pendingRemoteMove = nil }
        } message: { move in
            Text("This chat has only run on this device. From the next message on, its whole history is sent to \(model.profiles.first { $0.id == move.profileID }?.name ?? "the server").")
        }
    }
}

private extension View {
    /// Shows "with Local LLMs" under the Chats title on iOS 26 and later.
    @ViewBuilder
    func chatsSubtitle() -> some View {
        if #available(iOS 26.0, *) {
            navigationSubtitle("with Local LLMs")
        } else {
            self
        }
    }

    func renameConversationAlert(model: MobileAppModel, conversationID: Binding<UUID?>) -> some View {
        modifier(RenameConversationAlert(model: model, conversationID: conversationID))
    }

    func deleteConversationConfirmation(
        model: MobileAppModel,
        conversationID: Binding<UUID?>,
        onDelete: @escaping () -> Void = {}
    ) -> some View {
        confirmationDialog(
            "Delete this chat?",
            isPresented: Binding(
                get: { conversationID.wrappedValue != nil },
                set: { if !$0 { conversationID.wrappedValue = nil } }
            ),
            titleVisibility: .visible
        ) {
            Button("Delete Chat", role: .destructive) {
                if let id = conversationID.wrappedValue {
                    model.deleteConversation(id)
                    onDelete()
                }
                conversationID.wrappedValue = nil
            }
        } message: {
            Text("Its messages are removed from this device.")
        }
    }
}

private struct RenameConversationAlert: ViewModifier {
    let model: MobileAppModel
    @Binding var conversationID: UUID?
    @State private var title = ""

    func body(content: Content) -> some View {
        content
            .alert(
                "Rename Chat",
                isPresented: Binding(
                    get: { conversationID != nil },
                    set: { if !$0 { conversationID = nil } }
                )
            ) {
                TextField("Title", text: $title)
                Button("Save") {
                    if let id = conversationID { model.renameConversation(id, to: title) }
                    conversationID = nil
                }
                Button("Cancel", role: .cancel) { conversationID = nil }
            } message: {
                Text("Leave it empty to name the chat after its first message.")
            }
            .onChange(of: conversationID) { _, id in
                title = id.flatMap { id in model.conversations.first { $0.id == id }?.title } ?? ""
            }
    }
}

private struct AssistantStatusView: View {
    let isWorking: Bool
    let hasProblem: Bool

    private let frames = [
        "ThinkingMascotFrame1",
        "ThinkingMascotFrame2",
        "ThinkingMascotFrame3",
        "ThinkingMascotFrame4"
    ]

    var body: some View {
        ZStack(alignment: .bottomTrailing) {
            if isWorking {
                TimelineView(.periodic(from: .now, by: 0.22)) { context in
                    mascot(frameName(at: context.date))
                }
            } else {
                mascot(frames[0])
            }

            Circle()
                .fill(statusColor)
                .frame(width: 10, height: 10)
                .overlay {
                    Circle().stroke(Color(uiColor: .systemBackground), lineWidth: 2)
                }
                .shadow(radius: 1)
        }
        .frame(width: 34, height: 34)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(accessibilityLabel)
    }

    private func mascot(_ name: String) -> some View {
        Image(name)
            .resizable()
            .scaledToFit()
            .frame(width: 32, height: 32)
    }

    private func frameName(at date: Date) -> String {
        let index = Int(date.timeIntervalSinceReferenceDate / 0.22) % frames.count
        return frames[index]
    }

    private var statusColor: Color {
        if isWorking { return .orange }
        return hasProblem ? .red : .green
    }

    private var accessibilityLabel: String {
        if isWorking { return "Assistant is working" }
        return hasProblem ? "Assistant unavailable" : "Assistant ready"
    }
}

private struct ChatTranscript: View {
    private static let bottomID = "transcript-bottom"
    let model: MobileAppModel
    let conversationID: UUID
    @State private var isNearBottom = true
    /// Hides the keyboard. Tapping anywhere in the conversation calls it, in
    /// addition to swiping the conversation down.
    let dismissKeyboard: () -> Void

    var body: some View {
        ScrollViewReader { proxy in
            ScrollView {
                LazyVStack(spacing: 14) {
                    if model.messages.isEmpty {
                        ContentUnavailableView(
                            "Start a Conversation",
                            systemImage: "sparkles",
                            description: Text("Messages and tool activity stay on this device.")
                        )
                        .padding(.top, 60)
                    }
                    ForEach(model.messages) { message in
                        MessageBubble(message: message, displayText: displayText(for: message), model: model)
                            .id(message.id)
                    }
                    Color.clear
                        .frame(height: 1)
                        .id(Self.bottomID)
                }
                .padding()
            }
            .scrollDismissesKeyboard(.interactively)
            // Simultaneous, so links, text selection and tool disclosure
            // groups in the transcript keep working.
            .simultaneousGesture(TapGesture().onEnded(dismissKeyboard))
            // Follow a streaming reply only while the reader is at the
            // bottom; scrolling up to read stops the auto-scroll.
            .onScrollGeometryChange(for: Bool.self) { geometry in
                geometry.contentOffset.y + geometry.containerSize.height >= geometry.contentSize.height - 120
            } action: { _, nearBottom in
                isNearBottom = nearBottom
            }
            .onChange(of: model.messages.last?.text) {
                guard isNearBottom else { return }
                proxy.scrollTo(Self.bottomID, anchor: .bottom)
            }
            .onChange(of: model.messages.last?.localEnd) {
                // Why a reply ended, and Try Again, sit below its text.
                guard isNearBottom else { return }
                Task { @MainActor in withAnimation { proxy.scrollTo(Self.bottomID, anchor: .bottom) } }
            }
            .onChange(of: model.messages.count) {
                // A new message (yours, or the reply starting) always shows.
                proxy.scrollTo(Self.bottomID, anchor: .bottom)
            }
        }
    }
}

extension ChatTranscript {
    /// The assistant text with attachment citations resolved: a citation of
    /// a passage returned in this reply becomes a link to it; anything else
    /// is marked unverified.
    func displayText(for message: MobileChatMessage) -> String {
        guard message.role == .assistant else { return message.text }
        return DocumentCitations.render(message.text, returned: Set(message.sourceRefs ?? [])) { ref in
            model.citationLabel(ref, in: conversationID)
        }
    }
}

private struct MessageBubble: View {
    let message: MobileChatMessage
    let displayText: String
    var model: MobileAppModel?

    var body: some View {
        HStack {
            if message.role == .user { Spacer(minLength: 40) }
            VStack(alignment: .leading, spacing: 6) {
                Text(message.role == .user ? "You" : "Assistant")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(message.role == .user ? AnyShapeStyle(.white.opacity(0.8)) : AnyShapeStyle(Theme.accent))
                if let run = message.agentRun {
                    AgentRunCard(run: run)
                }
                if let record = message.taskGraph, let model {
                    GraphRunCard(record: record, model: model)
                }
                if message.role == .assistant, let reasoning = message.reasoning,
                   !reasoning.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
                    ReasoningDisclosure(
                        text: reasoning,
                        isThinking: message.isStreaming && message.text.isEmpty,
                        startsExpanded: !message.isStreaming && message.text.isEmpty
                    )
                }
                if message.role == .assistant, !(message.localEnd != nil && message.text.isEmpty) {
                    MobileRichMessageView(
                        source: message.text.isEmpty && message.isStreaming ? "Thinking…" : displayText
                    )
                } else if message.role != .assistant {
                    Text(message.text)
                        .foregroundStyle(.white)
                        .textSelection(.enabled)
                }
                if !message.attachments.isEmpty {
                    ScrollView(.horizontal) {
                        HStack {
                            ForEach(message.attachments) { attachment in
                                if let image = UIImage(data: attachment.data) {
                                    Image(uiImage: image)
                                        .resizable()
                                        .scaledToFill()
                                        .frame(width: 120, height: 90)
                                        .clipShape(RoundedRectangle(cornerRadius: 10))
                                        .accessibilityLabel("Attached image")
                                }
                            }
                        }
                    }
                    .scrollIndicators(.hidden)
                }
                if !message.toolActivities.isEmpty {
                    VStack(spacing: 8) {
                        ForEach(message.toolActivities) { activity in
                            ToolActivityView(activity: activity)
                        }
                    }
                    .padding(.top, 4)
                }
                if message.role == .assistant { LocalReplyFooter(message: message, model: model) }
                if message.role == .assistant, !message.isStreaming, !message.text.isEmpty {
                    ReplyActions(text: DocumentCitations.plainText(displayText))
                        .padding(.top, 2)
                }
            }
            .padding(14)
            .background {
                if message.role == .user {
                    UnevenRoundedRectangle(
                        topLeadingRadius: Theme.cardRadius, bottomLeadingRadius: Theme.cardRadius,
                        bottomTrailingRadius: 6, topTrailingRadius: Theme.cardRadius, style: .continuous
                    )
                    .fill(Theme.accentGradient)
                    .shadow(color: Theme.accent.opacity(0.25), radius: 10, x: 0, y: 4)
                }
            }
            .modifier(AssistantCard(isAssistant: message.role != .user))
            .environment(\.autoloadRemoteImages, RemoteImagePolicy.autoloads(message, inLocalChat: model?.currentLocalBinding != nil))
            if message.role != .user { Spacer(minLength: 24) }
        }
        // Contain, not combine: the Copy and Share buttons, citation links
        // and images stay reachable with VoiceOver.
        .accessibilityElement(children: .contain)
    }
}

/// The assistant's reply sits on a card; your messages use the accent fill.
private struct AssistantCard: ViewModifier {
    let isAssistant: Bool

    func body(content: Content) -> some View {
        if isAssistant { content.themedCard() } else { content }
    }
}

private struct ToolActivityView: View {
    let activity: MobileToolActivity

    var body: some View {
        DisclosureGroup {
            VStack(alignment: .leading, spacing: 6) {
                Text(activity.detail)
                    .foregroundStyle(.secondary)
                if let preview = activity.resultPreview, !preview.isEmpty {
                    Divider()
                    Text(preview)
                        .font(.caption.monospaced())
                        .textSelection(.enabled)
                        .lineLimit(8)
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.top, 6)
        } label: {
            HStack(spacing: 10) {
                IconTile(systemName: icon, tint: statusColor, size: 30)
                VStack(alignment: .leading, spacing: 1) {
                    Text(displayName)
                        .font(.subheadline.weight(.semibold))
                        .foregroundStyle(.primary)
                    Text(statusText)
                        .font(.caption)
                        .foregroundStyle(statusColor)
                }
                Spacer()
                if activity.status == .running || activity.status == .waitingForApproval {
                    ProgressView()
                        .controlSize(.small)
                }
            }
        }
        .padding(10)
        .background(Theme.raisedSurface, in: RoundedRectangle(cornerRadius: 16, style: .continuous))
        // Neutral title and chevron: the accent is kept for actions and links.
        .tint(.secondary)
        .accessibilityElement(children: .combine)
        .accessibilityLabel("\(displayName), \(statusText)")
    }

    /// Built-in tools get a friendly title. An MCP call keeps the exact
    /// server and tool names shown when it was approved.
    private var displayName: String {
        if activity.externalMCP == true { return activity.name }
        return activity.name.replacingOccurrences(of: "_", with: " ").capitalized
    }

    private var icon: String {
        switch activity.name {
        case "web_research": "doc.text.magnifyingglass"
        case "document_list", "document_search", "document_read": "doc.text"
        case "memory_search", "memory_list", "memory_remember", "memory_forget": "brain"
        case "web_search": "magnifyingglass"
        case "web_fetch": "globe"
        case "local_context": "location"
        case "ask_user": "questionmark.bubble"
        default: "wrench.and.screwdriver"
        }
    }

    private var statusText: String {
        switch activity.status {
        case .waitingForApproval: "Waiting for approval"
        case .running: "Running"
        case .completed: "Completed"
        case .failed: "Failed"
        case .rejected: "Rejected"
        }
    }

    private var statusColor: Color {
        switch activity.status {
        case .waitingForApproval: Theme.warning
        case .running: Theme.accent
        case .completed: Theme.success
        case .failed: Theme.danger
        case .rejected: .secondary
        }
    }
}

private struct ChatComposer: View {
    let model: MobileAppModel
    var isFocused: FocusState<Bool>.Binding
    @Environment(\.verticalSizeClass) private var verticalSizeClass
    @State private var selectedPhotos: [PhotosPickerItem] = []
    @State private var readingPhotos: [PhotosPickerItem] = []
    @State private var showVisionPicker = false
    @State private var showReadingPicker = false
    @State private var showFileImporter = false

    private static let documentTypes: [UTType] = [
        .pdf, .plainText, .utf8PlainText, UTType("net.daringfireball.markdown")
    ].compactMap { $0 }

    var body: some View {
        VStack(spacing: 8) {
            if let binding = model.currentLocalBinding {
                LocalChatIndicator(binding: binding, model: model)
            }
            if model.graph.policy.enabled, model.currentLocalBinding == nil {
                // With Task Graphs on, the three modes are one exclusive
                // choice; otherwise the ∞ button below toggles agent mode.
                ExecutionModeSelector(model: model)
            }
            if !model.draftAttachments.isEmpty {
                ScrollView(.horizontal) {
                    HStack {
                        ForEach(model.draftAttachments) { attachment in
                            AttachmentThumbnail(attachment: attachment) {
                                model.removeAttachment(attachment)
                            }
                        }
                    }
                }
                .scrollIndicators(.hidden)
            }
            // iPhone landscape puts everything in one row, so the keyboard
            // leaves room for the conversation; elsewhere the controls sit
            // above the message field. AnyLayout keeps the field the same
            // view across a rotation, so it keeps focus and the keyboard.
            let layout = isCompactHeight
                ? AnyLayout(HStackLayout(alignment: .bottom, spacing: 10))
                : AnyLayout(VStackLayout(spacing: 8))
            layout {
                if isCompactHeight {
                    // The mode label is left out; the highlighted icons
                    // already show it.
                    HStack(spacing: 10) { controls }
                        .padding(.bottom, 4)
                } else {
                    HStack(spacing: 18) {
                        controls
                        Spacer()
                        Text(modeTitle)
                            .font(.caption)
                            .foregroundStyle(.secondary)
                        if isFocused.wrappedValue {
                            // Lives in this row, above the message field, so it never
                            // covers the text or the Send button.
                            hideKeyboardButton
                        }
                    }
                    .animation(.default, value: isFocused.wrappedValue)
                }
                HStack(alignment: .bottom, spacing: 10) {
                    messageField(lines: isCompactHeight ? 1...3 : 2...8)
                    sendControl
                    if isCompactHeight && isFocused.wrappedValue {
                        // The top bar is hidden while typing here, so Stop
                        // moves into this row.
                        if model.isGenerating {
                            Button {
                                model.stop()
                            } label: {
                                ComposerIcon(systemName: "stop.fill", active: true, accessibilityLabel: "Stop")
                            }
                            .buttonStyle(.plain)
                            .disabled(model.isStoppingLocalReply)
                            .padding(.bottom, 4)
                        }
                        hideKeyboardButton
                            .padding(.bottom, 4)
                    }
                }
                .animation(isCompactHeight ? .default : nil, value: isFocused.wrappedValue)
            }
        }
        .padding(.horizontal)
        .padding(.vertical, isCompactHeight ? 6 : 16)
        .background(.bar)
        .photosPicker(
            isPresented: $showVisionPicker,
            selection: $selectedPhotos,
            maxSelectionCount: max(1, 4 - model.draftAttachments.count),
            matching: .images
        )
        .photosPicker(isPresented: $showReadingPicker, selection: $readingPhotos, maxSelectionCount: 5, matching: .images)
        .fileImporter(isPresented: $showFileImporter, allowedContentTypes: Self.documentTypes, allowsMultipleSelection: true) { result in
            switch result {
            case .success(let urls): model.attachFiles(urls)
            case .failure(let error): model.errorMessage = error.localizedDescription
            }
        }
        .onChange(of: readingPhotos) { _, items in
            guard !items.isEmpty else { return }
            Task {
                var images: [Data] = []
                for item in items {
                    if let data = try? await item.loadTransferable(type: Data.self) { images.append(data) }
                }
                readingPhotos = []
                if !images.isEmpty { model.attachImagesForReading(images) }
            }
        }
        .onChange(of: selectedPhotos) { _, items in
            Task {
                for item in items {
                    if let data = try? await item.loadTransferable(type: Data.self) {
                        model.addAttachment(data: data)
                    }
                }
                selectedPhotos = []
            }
        }
    }

    private var isCompactHeight: Bool { verticalSizeClass == .compact }

    private var modeTitle: String {
        if model.currentLocalBinding != nil { return "Text only" }
        return serverModeTitle
    }

    private var serverModeTitle: String {
        switch model.executionMode {
        case .graph: model.toolsEnabled ? "Graph" : "Graph, no tools"
        case .agent: model.toolsEnabled ? "Agent" : "Agent, no tools"
        case .chat: model.toolsEnabled ? "Tools" : "Chat"
        }
    }

    /// Reasoning, attachments, tools and agent mode.
    @ViewBuilder private var controls: some View {
        // Hidden rather than changed for an on-device chat, so the server
        // choices are still there when the chat goes back to one.
        if model.currentLocalBinding == nil { serverControls }
    }

    @ViewBuilder private var serverControls: some View {
        ReasoningMenu(model: model)
        Menu {
            Button("PDF, Text or Markdown File", systemImage: "doc") { showFileImporter = true }
            Button("Read Text from Screenshot or Image", systemImage: "text.viewfinder") { showReadingPicker = true }
            Button("Photo for the Model to See", systemImage: "photo") { showVisionPicker = true }
                .disabled(model.draftAttachments.count >= 4)
        } label: {
            ComposerIcon(
                systemName: "paperclip",
                active: !model.draftAttachments.isEmpty || !model.currentDocuments.isEmpty,
                accessibilityLabel: "Attach"
            )
        }
        Button {
            model.toolsEnabled.toggle()
        } label: {
            ComposerIcon(
                systemName: "wrench.and.screwdriver",
                active: model.toolsEnabled,
                accessibilityLabel: "Tools: web search, fetch, memory and device context"
            )
        }
        .buttonStyle(.plain)
        .accessibilityValue(model.toolsEnabled ? "Enabled" : "Disabled")
        if !model.graph.policy.enabled {
        Button {
            model.agentEnabled.toggle()
        } label: {
            ComposerIcon(
                systemName: "infinity",
                active: model.agentEnabled,
                accessibilityLabel: "Agent: plan, act and check the answer until it is done"
            )
        }
        .buttonStyle(.plain)
        .accessibilityValue(model.agentEnabled ? "Enabled" : "Disabled")
        }
    }

    private var hideKeyboardButton: some View {
        Button {
            isFocused.wrappedValue = false
        } label: {
            ComposerIcon(
                systemName: "keyboard.chevron.compact.down",
                active: false,
                accessibilityLabel: "Hide keyboard"
            )
        }
        .buttonStyle(.plain)
        .transition(.opacity)
    }

    private func messageField(lines: ClosedRange<Int>) -> some View {
        // Writes go through the model, which drops a sent message that the
        // field writes back (see ComposerEchoGuard). When it drops one, the
        // field is rebuilt so it no longer shows that text, and keeps focus.
        TextField("Message", text: Binding(
            get: { model.draft },
            set: { model.updateDraftFromComposer($0) }
        ), axis: .vertical)
            .lineLimit(lines)
            .textFieldStyle(.plain)
            .padding(.horizontal, 16)
            .padding(.vertical, isCompactHeight ? 8 : 12)
            .background(Theme.surface, in: RoundedRectangle(cornerRadius: Theme.controlRadius, style: .continuous))
            .overlay {
                RoundedRectangle(cornerRadius: Theme.controlRadius, style: .continuous)
                    .strokeBorder(isFocused.wrappedValue ? Theme.accent.opacity(0.6) : Theme.hairline, lineWidth: 1)
            }
            .submitLabel(.return)
            .focused(isFocused)
            .id(model.composerResetCount)
            .onChange(of: model.composerResetCount) {
                // After the old field has gone, so its focus loss does not
                // win over this.
                Task { @MainActor in isFocused.wrappedValue = true }
            }
    }

    /// While a reply is generating, Send queues the message instead (its
    /// icon changes); the ring around it shows the estimated context use and
    /// the badge the queued messages.
    private var sendControl: some View {
        ZStack(alignment: .topTrailing) {
            ZStack {
                ContextUsageRing(usage: model.contextUsage, isKnown: model.contextWindowIsKnown)
                    .frame(width: isCompactHeight ? 46 : 54, height: isCompactHeight ? 46 : 54)
                SendButton(
                    isQueueing: model.isGenerating,
                    isEnabled: !(model.draft.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
                        && model.draftAttachments.isEmpty)
                ) { model.send() }
            }
            if !model.currentQueuedMessages.isEmpty {
                Text("\(model.currentQueuedMessages.count)")
                    .font(.caption2.weight(.bold))
                    .foregroundStyle(.white)
                    .padding(4)
                    .frame(minWidth: 18, minHeight: 18)
                    .background(Theme.accent, in: Circle())
                    .offset(x: 4, y: -4)
                    .allowsHitTesting(false)
                    .accessibilityLabel("\(model.currentQueuedMessages.count) queued")
            }
        }
        .task(id: "\(model.activeProfile?.id.uuidString ?? "")|\(model.activeProfile?.model ?? "")") {
            model.refreshContextWindow()
            model.refreshReasoningCapability()
        }
    }
}

/// A thin ring around the Send button that fills as the next request uses
/// more of the model's context window: green, then orange from 70% and red
/// from 90%. It is a rough estimate, like the macOS app's.
private struct ContextUsageRing: View {
    let usage: (used: Int, total: Int)
    let isKnown: Bool

    private var fraction: Double {
        guard usage.total > 0 else { return 0 }
        return min(Double(usage.used) / Double(usage.total), 1)
    }

    private var tint: Color {
        switch fraction {
        case ..<0.7: Theme.success
        case ..<0.9: Theme.warning
        default: Theme.danger
        }
    }

    var body: some View {
        ZStack {
            Circle()
                .stroke(Color.secondary.opacity(0.18), lineWidth: 2.5)
            Circle()
                .trim(from: 0, to: max(fraction, 0.0001))
                .stroke(tint, style: StrokeStyle(lineWidth: 2.5, lineCap: .round))
                .rotationEffect(.degrees(-90))
                .animation(.easeOut(duration: 0.25), value: fraction)
        }
        .accessibilityElement()
        .accessibilityLabel("Context used")
        .accessibilityValue("About \(Int(fraction * 100)) percent of \(usage.total) tokens\(isKnown ? "" : ", assumed size")")
    }
}

/// A round Send button filled with the accent gradient; grey while empty.
private struct SendButton: View {
    let isQueueing: Bool
    let isEnabled: Bool
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            Image(systemName: isQueueing ? "text.badge.plus" : "arrow.up")
                .font(.system(size: 18, weight: .bold))
                .foregroundStyle(isEnabled ? Color.white : Color.secondary)
                .frame(width: 44, height: 44)
                .background {
                    if isEnabled {
                        Circle().fill(Theme.accentGradient)
                            .shadow(color: Theme.accent.opacity(0.35), radius: 8, x: 0, y: 3)
                    } else {
                        Circle().fill(Theme.raisedSurface)
                    }
                }
        }
        .buttonStyle(.plain)
        .disabled(!isEnabled)
        .accessibilityLabel(isQueueing ? "Queue message" : "Send")
        .animation(.snappy(duration: 0.2), value: isEnabled)
    }
}

private struct QueuedMessagesPanel: View {
    let model: MobileAppModel
    private var holdsMessages: Bool { model.currentQueuedMessages.contains { model.heldMessages[$0.id] != nil } }
    @Environment(\.verticalSizeClass) private var verticalSizeClass

    var body: some View {
        // iPhone landscape shows one queued message at a time (the rest
        // scroll) and no header; the badge on the queue button counts them.
        let isCompactHeight = verticalSizeClass == .compact
        VStack(alignment: .leading, spacing: 6) {
            if !isCompactHeight {
                Text("Up next \u{00B7} \(model.currentQueuedMessages.count)")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.secondary)
            }
            ScrollView {
                VStack(spacing: 6) {
                    ForEach(model.currentQueuedMessages) { queued in
                        VStack(alignment: .leading, spacing: 6) {
                        HStack(spacing: 8) {
                            Image(systemName: model.heldMessages[queued.id] == nil ? "clock" : "pause.circle")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                            Button {
                                model.editQueuedMessage(queued)
                            } label: {
                                Text(queued.text.isEmpty ? "Image" : queued.text)
                                    .font(.callout)
                                    .lineLimit(1)
                                    .frame(maxWidth: .infinity, alignment: .leading)
                            }
                            .buttonStyle(.plain)
                            .accessibilityHint("Moves this message back into the composer to edit it")
                            if !queued.attachments.isEmpty {
                                Label("\(queued.attachments.count)", systemImage: "photo")
                                    .font(.caption2)
                                    .foregroundStyle(.secondary)
                            }
                            Button("Remove queued message", systemImage: "xmark.circle.fill") {
                                model.removeQueuedMessage(queued)
                            }
                            .labelStyle(.iconOnly)
                            .foregroundStyle(.secondary)
                            .buttonStyle(.plain)
                        }
                        if let reason = model.heldMessages[queued.id] {
                            Text(reason)
                                .font(.caption)
                                .foregroundStyle(Theme.warning)
                                .fixedSize(horizontal: false, vertical: true)
                            Button("Send Now") { model.sendHeldMessage(queued) }
                                .font(.caption.weight(.semibold))
                                .buttonStyle(.bordered)
                                .disabled(model.isGenerating)
                        }
                        }
                        .padding(.horizontal, 10)
                        .padding(.vertical, 7)
                        .background(Theme.surface, in: RoundedRectangle(cornerRadius: 12, style: .continuous))
                    }
                }
            }
            .frame(maxHeight: isCompactHeight ? 36 : (holdsMessages ? 200 : 120))
            .fixedSize(horizontal: false, vertical: model.currentQueuedMessages.count < (isCompactHeight ? 2 : 3))
        }
        .padding(.horizontal)
        .padding(.top, isCompactHeight ? 6 : 10)
        .background(.bar)
    }
}

private struct ComposerIcon: View {
    let systemName: String
    let active: Bool
    let accessibilityLabel: String
    var badge: String? = nil

    var body: some View {
        Image(systemName: systemName)
            .font(.title3)
            .foregroundStyle(active ? Theme.accent : Color.secondary)
            .frame(width: 36, height: 36)
            .background(active ? Theme.accent.opacity(0.16) : Theme.raisedSurface.opacity(0.6), in: Circle())
            .overlay(alignment: .topTrailing) {
                if let badge {
                    Text(badge)
                        .font(.system(size: 9, weight: .bold))
                        .foregroundStyle(active ? Color.white : Color.secondary)
                        .padding(.horizontal, 4)
                        .padding(.vertical, 1)
                        .background(active ? AnyShapeStyle(Theme.accent) : AnyShapeStyle(Theme.raisedSurface), in: Capsule())
                        .offset(x: 6, y: -4)
                        .accessibilityHidden(true)
                }
            }
            .accessibilityLabel(accessibilityLabel)
    }
}

/// The model's reasoning for a reply, collapsed above the answer. It is
/// plain text (never rendered as Markdown) and is not sent back to the model.
private struct ReasoningDisclosure: View {
    let text: String
    let isThinking: Bool
    @State private var expanded: Bool

    init(text: String, isThinking: Bool, startsExpanded: Bool) {
        self.text = text
        self.isThinking = isThinking
        _expanded = State(initialValue: startsExpanded)
    }

    var body: some View {
        DisclosureGroup(isExpanded: $expanded) {
            Text(text.trimmingCharacters(in: .whitespacesAndNewlines))
                .font(.footnote)
                .foregroundStyle(.secondary)
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.top, 4)
        } label: {
            Label(isThinking ? "Thinking…" : "Thought", systemImage: "brain")
                .font(.caption.weight(.medium))
                .foregroundStyle(.secondary)
        }
        .tint(.secondary)
    }
}

/// The brain menu. It offers only what the active model accepts and shows
/// the setting actually in effect: a choice the model cannot take (Off on
/// GPT-OSS, a level on an on/off model) is shown as what it becomes.
private struct ReasoningMenu: View {
    let model: MobileAppModel

    private var capability: ReasoningCapability { model.activeReasoningCapability }
    private var effective: MobileReasoning { model.effectiveReasoning }

    var body: some View {
        Menu {
            Section {
                ForEach(capability.offered) { choice in
                    Button {
                        model.reasoning = choice
                    } label: {
                        if effective == choice {
                            Label(choice.title, systemImage: "checkmark")
                        } else {
                            Text(choice.title)
                        }
                    }
                }
            } footer: {
                Text(Self.footer(capability, chosen: model.reasoning, effective: effective))
            }
        } label: {
            ComposerIcon(
                systemName: "brain",
                active: effective.isThinking,
                accessibilityLabel: "Reasoning",
                badge: effective.badge
            )
        }
        .accessibilityValue(effective.title)
    }

    static func footer(_ capability: ReasoningCapability, chosen: MobileReasoning, effective: MobileReasoning) -> String {
        let note = chosen != effective ? "\(chosen.title) isn't available for this model; \(effective.title) is used. " : ""
        switch capability {
        case .unknown: return note + "Not reported for this model; every setting is sent as chosen."
        case .unsupported: return note + "The server reports no reasoning control for this model."
        case .toggle: return note + "This model only turns reasoning on or off."
        case .levels(let canDisable): return note + (canDisable ? "This model accepts effort levels." : "This model always reasons; Low is the least.")
        }
    }
}

extension MobileReasoning {
    /// Whether this setting asks the model to reason.
    var isThinking: Bool {
        switch self {
        case .automatic, .off: false
        case .on, .low, .medium, .high: true
        }
    }

    /// The short mark on the brain icon; Automatic has none.
    var badge: String? {
        switch self {
        case .automatic: nil
        case .off: "Off"
        case .on: "On"
        case .low: "L"
        case .medium: "M"
        case .high: "H"
        }
    }
}

private struct AttachmentThumbnail: View {
    let attachment: MobileAttachment
    let remove: () -> Void

    var body: some View {
        if let image = UIImage(data: attachment.data) {
            ZStack(alignment: .topTrailing) {
                Image(uiImage: image)
                    .resizable()
                    .scaledToFill()
                    .frame(width: 76, height: 58)
                    .clipShape(RoundedRectangle(cornerRadius: 10))
                Button("Remove attachment", systemImage: "xmark.circle.fill", action: remove)
                    .labelStyle(.iconOnly)
                    .foregroundStyle(.white, .black.opacity(0.65))
                    .offset(x: 5, y: -5)
            }
        }
    }
}

private struct UserQuestionView: View {
    let question: String
    let model: MobileAppModel

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text(question).font(.headline)
            HStack {
                TextField("Your answer", text: Bindable(model).questionAnswer)
                    .textFieldStyle(.roundedBorder)
                    .onSubmit(model.submitQuestion)
                Button("Answer") { model.submitQuestion() }
                    .buttonStyle(AccentButtonStyle())
                    .disabled(model.questionAnswer.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
            }
        }
        .padding()
        .background(Theme.accent.opacity(0.10))
    }
}

private struct ToolApprovalView: View {
    let approval: PendingToolApproval
    let model: MobileAppModel

    var body: some View {
        NavigationStack {
            VStack(alignment: .leading, spacing: 18) {
                HStack(spacing: 12) {
                    IconTile(systemName: "checkmark.shield.fill", tint: Theme.warning, size: 40)
                    Text("Approval required")
                        .font(.title2.weight(.semibold))
                }
                LabeledContent("Tool", value: approval.name)
                Text(approval.summary)
                    .font(.callout)
                    .textSelection(.enabled)
                Spacer()
                HStack {
                    Button("Reject", role: .cancel) { model.resolveApproval(false) }
                        .buttonStyle(.bordered)
                    Spacer()
                    Button(approval.allowTitle) { model.resolveApproval(true) }
                        .buttonStyle(AccentButtonStyle())
                }
            }
            .padding()
            .navigationTitle("Approval")
            .navigationBarTitleDisplayMode(.inline)
        }
    }
}

private struct ProviderListScreen: View {
    let model: MobileAppModel
    @State private var editingProfile: MobileProviderProfile?

    var body: some View {
        NavigationStack {
            List {
                Section("On This Device") {
                    NavigationLink {
                        ManageModelsScreen(model: model)
                    } label: {
                        HStack(spacing: 12) {
                            IconTile(systemName: "iphone", tint: Theme.accent, size: 44)
                            VStack(alignment: .leading, spacing: 3) {
                                Text("Manage Models").font(.headline)
                                Text(model.activeLocalModel?.displayName ?? "Apple Intelligence and downloaded models")
                                    .font(.subheadline)
                                    .foregroundStyle(.secondary)
                            }
                        }
                    }
                    .listRowBackground(Color.clear)
                }
                Section("Servers") {
                if model.profiles.isEmpty {
                    Text("Add Ollama, LM Studio, or another OpenAI-compatible server.")
                        .foregroundStyle(.secondary)
                        .listRowBackground(Color.clear)
                }
                ForEach(model.profiles) { profile in
                    Button {
                        editingProfile = profile
                    } label: {
                        ProviderRow(profile: profile, isActive: model.activeLocalModel == nil && profile.id == model.activeProfileID)
                    }
                    .buttonStyle(.plain)
                    .listRowBackground(Color.clear)
                    .listRowSeparator(.hidden)
                    .listRowInsets(EdgeInsets(top: 6, leading: 16, bottom: 6, trailing: 16))
                    .swipeActions {
                        Button("Delete", role: .destructive) { model.deleteProfile(profile) }
                    }
                }
                }
            }
            .listStyle(.plain)
            .themedBackground()
            .navigationTitle("Providers")
            .toolbar {
                Button("Add Provider", systemImage: "plus") {
                    editingProfile = model.addProfile()
                }
            }
            .sheet(item: $editingProfile) { profile in
                ProviderEditor(model: model, profile: profile)
            }
        }
    }
}

private struct ProviderRow: View {
    let profile: MobileProviderProfile
    let isActive: Bool

    var body: some View {
        HStack(spacing: 12) {
            IconTile(systemName: Theme.systemImage(for: profile.type), tint: Theme.tint(for: profile.type), size: 44)
            VStack(alignment: .leading, spacing: 3) {
                Text(profile.name).font(.headline)
                Text(profile.model.isEmpty ? "No model selected" : profile.model)
                    .font(.subheadline)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                Text("\(profile.type.title) \u{00B7} \(profile.baseURL)")
                    .font(.caption)
                    .foregroundStyle(.tertiary)
                    .lineLimit(1)
            }
            Spacer()
            if isActive {
                Text("Active")
                    .font(.caption.weight(.semibold))
                    .foregroundStyle(.white)
                    .padding(.horizontal, 10)
                    .padding(.vertical, 4)
                    .background(Theme.accentGradient, in: Capsule())
            }
        }
        .padding(14)
        .themedCard()
        .contentShape(Rectangle())
    }
}

private struct ProviderEditor: View {
    let model: MobileAppModel
    @Environment(\.dismiss) private var dismiss
    @State private var profile: MobileProviderProfile
    @State private var apiKey: String

    init(model: MobileAppModel, profile: MobileProviderProfile) {
        self.model = model
        _profile = State(initialValue: profile)
        _apiKey = State(initialValue: model.apiKey(for: profile))
    }

    var body: some View {
        NavigationStack {
            Form {
                Section("Provider") {
                    TextField("Name", text: $profile.name)
                    Picker("Type", selection: $profile.type) {
                        ForEach(MobileProviderType.allCases) { type in
                            Text(type.title).tag(type)
                        }
                    }
                    .onChange(of: profile.type) { oldType, newType in
                        if profile.baseURL == oldType.defaultBaseURL || profile.baseURL.isEmpty {
                            profile.baseURL = newType.defaultBaseURL
                        }
                    }
                    TextField("Base URL", text: $profile.baseURL)
                        .textInputAutocapitalization(.never)
                        .keyboardType(.URL)
                        .autocorrectionDisabled()
                    SecureField("API key (optional)", text: $apiKey)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                }

                Section {
                    TextField("Model ID", text: $profile.model)
                        .textInputAutocapitalization(.never)
                        .autocorrectionDisabled()
                    TextField("Context size (tokens)", text: Binding(
                        get: { profile.contextWindow.map(String.init) ?? "" },
                        set: { text in
                            let digits = text.filter(\.isNumber)
                            profile.contextWindow = Int(digits).flatMap { $0 > 0 ? $0 : nil }
                        }
                    ), prompt: Text("Ask the server"))
                    .keyboardType(.numberPad)
                    Button {
                        model.saveProfile(profile, apiKey: apiKey)
                        model.discoverModels()
                    } label: {
                        if model.isDiscoveringModels {
                            ProgressView()
                        } else {
                            Label("Discover Models", systemImage: "arrow.triangle.2.circlepath")
                        }
                    }
                    .disabled(model.isDiscoveringModels)
                    ForEach(model.discoveredModels, id: \.self) { discovered in
                        Button(discovered) {
                            profile.model = discovered
                            model.useModel(discovered)
                        }
                    }
                } header: {
                    Text("Model")
                } footer: {
                    Text("Context size drives the ring around Send. Leave it empty to ask the server (LM Studio, Ollama, vLLM, llama.cpp); otherwise 8192 is assumed.")
                }

                Section {
                    Text("On iPhone, localhost points to the phone. For a provider on your Mac, use its Wi-Fi address and allow the server to listen on your local network.")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
            }
            .themedBackground()
            .navigationTitle("Provider")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button("Save") {
                        model.saveProfile(profile, apiKey: apiKey)
                        dismiss()
                    }
                }
            }
        }
    }
}

#Preview {
    ContentView()
}
