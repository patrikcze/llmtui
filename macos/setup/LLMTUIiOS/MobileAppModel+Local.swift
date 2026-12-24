import Foundation

/// The on-device reply in progress. Every engine callback names its
/// generation, and one that does not match this is dropped.
struct LocalTurnState {
    let generationID: UUID
    let conversationID: UUID
    let assistantID: UUID
    let binding: LocalModelBinding
    /// Set the moment the reply is stopped, before the engine has drained.
    var ended: LocalReplyEnd?
}

struct PendingRemoteMove: Identifiable, Equatable {
    let conversationID: UUID
    let profileID: UUID
    var id: UUID { conversationID }
}

/// What on-device chats can do in this release: text only.
enum LocalCapabilities {
    static let graphUnavailable = "Task Graphs need a server. This chat runs on this device, which supports text chat only."
    static let imagesUnavailable = "The on-device model cannot see images. Remove the photo, or choose a server for this chat."
    static let documentsUnavailable = "Reading attachments needs tools, which on-device models do not have here. Remove the attachments, or choose a server for this chat."
    static let summary = "On-device chats are text only: no tools, Agent, Graph, MCP, web or images."
}

enum LocalEngines {
    static func make(_ backend: LocalBackend) -> (any LocalEngine)? {
        switch backend {
        case .apple:
            #if canImport(FoundationModels)
            if #available(iOS 26.0, *) { return SystemLanguageEngine() }
            #endif
            return nil
        #if LOCAL_MLX
        case .mlx: return MLXLanguageEngine()
        #endif
        #if LOCAL_GGUF
        case .gguf: return GGUFLanguageEngine()
        #endif
        default: return nil
        }
    }
}

extension MobileAppModel {
    private static let activeLocalKey = "iosActiveLocalModel"

    /// The app's own instructions for on-device chats. Memories, tools and
    /// anything read from outside stay out of them.
    static let localInstructions = """
    You are a helpful assistant running on the user's device, without internet access or tools. Answer in the language of the user's message. Be concise and use Markdown. If you do not know something or it may have changed recently, say so.
    """

    // MARK: - Setup

    func connectLocalModels() {
        if let data = localDefaults.data(forKey: Self.activeLocalKey) {
            activeLocalModel = try? JSONDecoder().decode(LocalModelBinding.self, from: data)
        }
        localMonitor.onChange = { [weak self] in self?.localConditionsChanged() }
        localMonitor.onMemoryWarning = { [weak self] in self?.localMemoryWarning() }
        localModels.verificationBlocker = { [weak self] in
            guard let self else { return "Paused." }
            if self.localRuntime.isBusy { return "Checking waits until the current reply finishes." }
            if !LocalResourcePolicy.decide(self.localMonitor.refresh()).allowsVerification { return "Checking waits until the app is open and the device is cooler." }
            return nil
        }
        localModels.beforeDelete = { [weak self] binding in
            guard let self else { return }
            if self.localTurn?.binding == binding { self.stop() }
            if self.localRuntime.resident == binding || self.localRuntime.inUse == binding { await self.localRuntime.unload() }
        }
        if usesLocalModels { startLocalSupport() }
    }

    /// Whether this user has chosen an on-device model anywhere.
    private var usesLocalModels: Bool {
        activeLocalModel != nil || conversations.contains { $0.localBinding != nil }
    }

    /// Reads the installed models and starts watching the device's
    /// conditions. Called on first use, never for server-only users.
    func startLocalSupport() {
        localMonitor.start()
        localModels.refresh()
        refreshSystemModel()
    }

    func refreshSystemModel() { systemModel = checkSystemModel() }

    // MARK: - Choosing a model

    /// The on-device model of the open chat, or of the next new one when no
    /// chat is open.
    var currentLocalBinding: LocalModelBinding? {
        if let currentConversation { return currentConversation.localBinding }
        return activeLocalModel
    }

    func setActiveLocalModel(_ binding: LocalModelBinding?) {
        guard activeLocalModel != binding else { return }
        activeLocalModel = binding
        if let binding, let data = try? JSONEncoder().encode(binding) {
            localDefaults.set(data, forKey: Self.activeLocalKey)
        } else {
            localDefaults.removeObject(forKey: Self.activeLocalKey)
        }
    }

    /// Uses an on-device model for the open chat and new ones. Nothing
    /// leaves the device, so this needs no confirmation.
    func selectLocalModel(_ binding: LocalModelBinding) {
        guard !isGenerating else { errorMessage = "Stop the current reply before changing the model."; return }
        startLocalSupport()
        setActiveLocalModel(binding)
        hasRuntimeProblem = false
        discoveredModels = []
        guard let id = currentConversationID, let index = conversationIndex(id) else { return }
        conversations[index].localBinding = binding
        conversations[index].profileID = nil
        persistConversation(id)
        if let resident = localRuntime.resident, resident != binding { Task { await localRuntime.unload() } }
    }

    /// Moves the chat to the server the user confirmed. Attachment consent
    /// does not come along: files added while on this device were never
    /// covered by it.
    func confirmRemoteMove() {
        guard let move = pendingRemoteMove else { return }
        pendingRemoteMove = nil
        guard !isGenerating, move.conversationID == currentConversationID, let index = conversationIndex(move.conversationID),
              profiles.contains(where: { $0.id == move.profileID }) else { return }
        conversations[index].documentConsentProfileIDs = nil
        applyProfile(move.profileID)
    }

    /// Why `binding` cannot answer now, or nil.
    func localUnavailableReason(_ binding: LocalModelBinding) -> String? {
        if binding.backend == .apple {
            return systemModel.isUsable ? nil : "\(systemModel.title). \(systemModel.detail)"
        }
        guard let entry = localModels.catalog.entry(for: binding), entry.backend == LocalBuild.downloadedBackend else {
            return LocalModelError.notInstalled(binding.displayName).localizedDescription
        }
        guard localModels.experimentalEnabled else { return "Downloaded models are off. Turn them on in Manage Models." }
        switch localModels.state(of: entry) {
        case .installed: return nil
        case .damaged: return LocalModelError.damaged(entry.displayName).localizedDescription
        default: return LocalModelError.notInstalled(entry.displayName).localizedDescription
        }
    }

    func localContextWindow(_ binding: LocalModelBinding) -> Int {
        binding.backend == .apple ? (SystemModelAvailability.contextSize() ?? LocalResourcePolicy.contextTokens) : LocalResourcePolicy.contextTokens
    }

    /// What the open chat shows as its problem, for the status dot.
    var currentModelIsMissing: Bool {
        if let binding = currentLocalBinding { return localUnavailableReason(binding) != nil }
        return activeProfile?.model.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty != false
    }

    // MARK: - Sending

    /// Where a message written in this chat now would go.
    func target(of conversationID: UUID) -> MobileTurnTarget? {
        guard let conversation = conversations.first(where: { $0.id == conversationID }) else { return nil }
        if let binding = conversation.localBinding { return .local(binding) }
        return profile(for: conversation).map { .server(id: $0.id, type: $0.type) }
    }

    /// Why a message cannot be sent on this device, checked before the
    /// draft or a queued message is taken.
    private func localBlocker(_ binding: LocalModelBinding, conversationID: UUID?) -> String? {
        if !documents.documents(in: conversationID).isEmpty { return LocalCapabilities.documentsUnavailable }
        startLocalSupport()
        return localUnavailableReason(binding)
    }

    private var localPolicyBlocker: String? {
        let decision = LocalResourcePolicy.decide(localMonitor.refresh())
        return decision.blocked == nil ? nil : decision.blockedMessage
    }

    func sendLocal(text: String, rawDraft: String, binding: LocalModelBinding) {
        guard draftAttachments.isEmpty else { errorMessage = LocalCapabilities.imagesUnavailable; return }
        guard TaskGraphCommand(text) == nil else { errorMessage = LocalCapabilities.graphUnavailable; return }
        if let blocker = localBlocker(binding, conversationID: currentConversationID) { errorMessage = blocker; return }
        let conversationID = currentConversationID ?? newConversation()
        if isGenerating {
            guard queuedMessages.count < 10 else { errorMessage = "You can queue up to 10 messages."; return }
            queuedMessages.append(MobileQueuedMessage(
                conversationID: conversationID, text: text, attachments: [], options: Self.localOptions, target: .local(binding)
            ))
            clearDraft(sent: rawDraft)
            return
        }
        if let blocker = localPolicyBlocker { errorMessage = blocker; return }
        clearDraft(sent: rawDraft)
        dispatchLocal(text: text, conversationID: conversationID, binding: binding)
    }

    /// Chat only, whatever the composer's saved server choices are.
    static let localOptions = MobileTurnOptions(toolsEnabled: false, reasoning: .off)

    /// Runs one on-device reply. Nothing in here can reach `runtime`, the
    /// Keychain, the tool catalog or MCP.
    func dispatchLocal(text: String, conversationID: UUID, binding: LocalModelBinding) {
        guard !isGenerating, let index = conversationIndex(conversationID) else { return }
        if let blocker = localBlocker(binding, conversationID: conversationID) ?? localPolicyBlocker {
            errorMessage = blocker
            return
        }
        conversations[index].messages.append(MobileChatMessage(role: .user, text: text))
        let prompt = Self.localPrompt(from: conversations[index].messages)
        var reply = MobileChatMessage(role: .assistant, text: "", isStreaming: true)
        reply.localModel = binding
        conversations[index].messages.append(reply)
        if !conversations[index].hasCustomTitle {
            conversations[index].title = MobileConversation.automaticTitle(for: conversations[index].messages)
        }
        let state = LocalTurnState(generationID: UUID(), conversationID: conversationID, assistantID: reply.id, binding: binding)
        localTurn = state
        isGenerating = true
        generatingConversationID = conversationID
        hasRuntimeProblem = false
        persistConversation(conversationID)
        localModels.suspend(onlyVerification: true, reason: "Checking waits until the current reply finishes.")

        let request = LocalTurnRequest(
            generationID: state.generationID, conversationID: conversationID, binding: binding,
            instructions: Self.localInstructions, messages: prompt,
            limits: LocalResourcePolicy.decide(localMonitor.signals).limits
        )
        let entry = localModels.catalog.entry(for: binding)
        generationTask = Task { [weak self] in
            guard let self else { return }
            do {
                let outcome = try await self.localRuntime.run(
                    request,
                    decide: { LocalResourcePolicy.decide(self.localMonitor.refresh()) },
                    requiredHeadroom: entry?.requiredHeadroomBytes,
                    signals: { self.localMonitor.refresh() },
                    model: { binding.backend == .apple ? nil : try await self.localModels.open(binding) },
                    emit: { [weak self] event in await self?.applyLocal(event, generationID: state.generationID) }
                )
                self.completeLocalTurn(state.generationID, outcome: outcome)
            } catch is CancellationError {
                self.endLocalTurn(.stopped)
            } catch {
                self.failLocalTurn(state.generationID, error: error)
            }
            self.localTurn = nil
            self.finishGeneration(conversationID: conversationID, assistantID: state.assistantID)
            self.localModels.resumeSuspended()
        }
    }

    /// The turns the model sees: complete exchanges, then the new message.
    /// An interrupted reply is left out together with its question, so a
    /// partial answer is never taken for a real one and roles alternate.
    static func localPrompt(from messages: [MobileChatMessage]) -> [LocalPromptMessage] {
        var prompt: [LocalPromptMessage] = []
        var question: MobileChatMessage?
        for message in messages {
            switch message.role {
            case .user: question = message
            case .assistant:
                guard let asked = question, !message.isStreaming, !message.text.isEmpty,
                      message.localEnd?.isInterruption != true else { question = nil; continue }
                prompt.append(LocalPromptMessage(role: .user, text: asked.text.isEmpty ? unseenImage : asked.text))
                prompt.append(LocalPromptMessage(role: .assistant, text: message.text))
                question = nil
            default: break
            }
        }
        // Reached with the message just sent, which always has text.
        if let question { prompt.append(LocalPromptMessage(role: .user, text: question.text)) }
        return prompt
    }

    /// Stands in for a photo sent without text while the chat used a server.
    private static let unseenImage = "(A photo you cannot see.)"

    // MARK: - Engine events

    func applyLocal(_ event: LocalEvent, generationID: UUID) {
        guard let turn = localTurn, turn.generationID == generationID, turn.ended == nil else { return }
        switch event {
        case .append(let text): bufferDelta(text, to: turn.assistantID)
        case .replace(let text): bufferReplacement(text, of: turn.assistantID)
        case .trimmed(let turns):
            guard let (c, m) = location(of: turn.assistantID) else { return }
            conversations[c].messages[m].localTrimmedTurns = turns
        }
    }

    private func completeLocalTurn(_ generationID: UUID, outcome: LocalTurnOutcome) {
        guard let turn = localTurn, turn.generationID == generationID, turn.ended == nil else { return }
        flushStreamedText()
        guard let (c, m) = location(of: turn.assistantID) else { return }
        if conversations[c].messages[m].text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            conversations[c].messages[m].localEnd = .empty
        } else if outcome.finish == .limit {
            conversations[c].messages[m].localEnd = .limit
        }
    }

    private func failLocalTurn(_ generationID: UUID, error: any Error) {
        guard let turn = localTurn, turn.generationID == generationID, turn.ended == nil else { return }
        var end = LocalReplyEnd.failed
        if case LocalModelError.paused(let why, _) = error { end = why }
        if case LocalModelError.notEnoughMemory = error { end = .memory }
        endLocalTurn(end)
        if end == .failed { hasRuntimeProblem = true }
        if end != .background { errorMessage = error.localizedDescription }
    }

    /// Ends the reply on screen at once. The engine may still be draining;
    /// `isGenerating` stays true until it has, so nothing new starts early.
    func endLocalTurn(_ end: LocalReplyEnd) {
        guard let turn = localTurn, turn.ended == nil else { return }
        flushStreamedText()
        localTurn?.ended = end
        localRuntime.noteCancellation()
        if let (c, m) = location(of: turn.assistantID) {
            conversations[c].messages[m].localEnd = end
            conversations[c].messages[m].isStreaming = false
        }
        persistConversation(turn.conversationID)
        guard end != .stopped else { return }
        // The app ended it, not the user: what was queued waits for a tap.
        for queued in queuedMessages where queued.conversationID == turn.conversationID {
            heldMessages[queued.id] = "\(end.label) Send this when you are ready."
        }
    }

    /// Whether the reply was stopped but the engine is still finishing.
    var isStoppingLocalReply: Bool { isGenerating && localRuntime.phase == .draining }

    private func interruptLocal(_ end: LocalReplyEnd) {
        guard localTurn != nil else { return }
        endLocalTurn(end)
        generationTask?.cancel()
        generationTask = nil
    }

    /// Runs an interrupted reply again, only when the user asks. The old
    /// attempt is replaced, so its question is not in the chat twice.
    func retryLocalReply(_ messageID: UUID) {
        guard !isGenerating, let id = currentConversationID, let index = conversationIndex(id) else { return }
        guard let binding = conversations[index].localBinding else {
            errorMessage = "This chat now uses a server. Send the message again to ask it."
            return
        }
        let messages = conversations[index].messages
        guard messages.last?.id == messageID, messages.last?.localEnd?.isInterruption == true, messages.count >= 2,
              messages[messages.count - 2].role == .user else { return }
        if let blocker = localBlocker(binding, conversationID: id) ?? localPolicyBlocker { errorMessage = blocker; return }
        let text = messages[messages.count - 2].text
        conversations[index].messages.removeLast(2)
        dispatchLocal(text: text, conversationID: id, binding: binding)
    }

    func canRetryLocalReply(_ message: MobileChatMessage) -> Bool {
        !isGenerating && message.localEnd?.isInterruption == true && messages.last?.id == message.id && currentLocalBinding != nil
    }

    // MARK: - Queue

    /// The first queued message that may start by itself. A chat's messages
    /// keep their order, so one that must wait holds the rest of its chat.
    func nextSendableMessage() -> MobileQueuedMessage? {
        heldMessages = heldMessages.filter { held in queuedMessages.contains { $0.id == held.key } }
        var waiting: Set<UUID> = []
        for queued in queuedMessages where !waiting.contains(queued.conversationID) {
            if heldMessages[queued.id] == nil, let reason = holdReason(queued) { heldMessages[queued.id] = reason }
            if heldMessages[queued.id] == nil { return queued }
            waiting.insert(queued.conversationID)
        }
        return nil
    }

    private func holdReason(_ queued: MobileQueuedMessage) -> String? {
        guard let intended = queued.target else { return nil }
        guard target(of: queued.conversationID) == intended else {
            return "This was written for another model. Send it with the current one, edit it or remove it."
        }
        guard case .local(let binding) = intended else { return nil }
        if let blocker = localBlocker(binding, conversationID: queued.conversationID) { return blocker }
        let decision = LocalResourcePolicy.decide(localMonitor.refresh())
        if decision.blocked != nil { return decision.blockedMessage }
        return decision.drainsQueue ? nil : "Waiting: Low Power Mode is on or the device is warm. Send it when you are ready."
    }

    /// Sends a held message now, with the chat's current model.
    func sendHeldMessage(_ queued: MobileQueuedMessage) {
        guard !isGenerating, graph.review == nil, let position = queuedMessages.firstIndex(where: { $0.id == queued.id }) else { return }
        guard let current = target(of: queued.conversationID) else { errorMessage = MobileChatError.noProvider.localizedDescription; return }
        if case .local(let binding) = current {
            guard queued.attachments.isEmpty else { errorMessage = LocalCapabilities.imagesUnavailable; return }
            if let blocker = localBlocker(binding, conversationID: queued.conversationID) ?? localPolicyBlocker { errorMessage = blocker; return }
        }
        queuedMessages.remove(at: position)
        heldMessages[queued.id] = nil
        dispatch(text: queued.text, attachments: queued.attachments, options: queued.options, conversationID: queued.conversationID)
    }

    // MARK: - Device conditions

    private func localConditionsChanged() {
        let decision = LocalResourcePolicy.decide(localMonitor.signals)
        if let blocked = decision.blocked {
            interruptLocal(blocked)
            Task { await localRuntime.unload() }
        }
        if decision.allowsVerification {
            localModels.resumeSuspended()
        } else {
            localModels.suspend(onlyVerification: true, reason: "Checking waits until the device is cooler.")
        }
    }

    private func localMemoryWarning() {
        interruptLocal(.memory)
        Task { await localRuntime.unload() }
    }

    /// Before `.background`: no new GPU step starts from here on.
    func localSceneWillResignActive() { localRuntime.gate.set(open: false) }

    func localSceneDidEnterBackground() {
        localRuntime.gate.set(open: false)
        interruptLocal(.background)
        localMonitor.setForeground(false)
        localModels.suspend(onlyVerification: false, reason: "Paused while the app is not open.")
    }

    func localSceneDidBecomeActive() {
        localRuntime.gate.set(open: true)
        localMonitor.setForeground(true)
        guard usesLocalModels || localModels.store.exists else { return }
        // Once per launch: also clears leftovers for someone who no longer
        // uses any on-device model.
        localModels.refresh()
        refreshSystemModel()
        localModels.resumeSuspended(foreground: true)
    }
}
