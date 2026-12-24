import Foundation
@testable import LLMTUIiOS
import Testing

/// On-device chats through the app model: where a message goes, what stops
/// it, and that none of it reaches a server. `NetworkRecorder` sits in the
/// session the app uses for every provider request (chat, model lists and
/// probes); it does not see WKWebView, image loading or MCP sockets, which
/// other tests cover by policy.
@MainActor
@Suite(.serialized)
struct LocalChatTests {
    // MARK: - Basic chat

    @Test func aFirstChatNeedsNoServer() async throws {
        let world = try await LocalWorld()
        world.model.profiles = []
        world.model.activeProfileID = nil
        world.startLocalChat(.appleSystem)
        world.send("Hello")
        #expect(await world.idle())
        #expect(world.model.messages.map(\.text) == ["Hello", "Paris"] && world.model.errorMessage == nil)
        #expect(NetworkRecorder.requests.isEmpty)
    }

    @Test func theModelSeesEarlierTurnsOnceAndOtherChatsNever() async throws {
        let world = try await LocalWorld()
        world.startLocalChat()
        world.send("My number is 4711")
        #expect(await world.idle())
        world.send("What is my number?")
        #expect(await world.idle())
        #expect(world.engine.requests.last?.messages.map(\.text) == ["My number is 4711", "Paris", "What is my number?"])
        world.model.newConversation()
        world.send("Fresh")
        #expect(await world.idle())
        #expect(world.engine.requests.last?.messages.map(\.text) == ["Fresh"])
        #expect(world.engine.calls.filter { $0.hasPrefix("load") }.count == 1)
    }

    @Test func cumulativeSnapshotsReplaceRatherThanRepeat() async throws {
        let world = try await LocalWorld(engine: FakeLocalEngine { _, emit in
            for text in ["Př", "Příliš", "Příliš 👩‍👩‍👧", "Změněný začátek 🐎"] {
                await emit(.replace(text))
                try await Task.sleep(for: .milliseconds(30))
            }
            return LocalTurnOutcome(finish: .complete)
        })
        world.startLocalChat(.appleSystem)
        world.send("Ahoj")
        #expect(await world.idle())
        #expect(world.model.messages.last?.text == "Změněný začátek 🐎")
    }

    @Test func aReplacementDropsPiecesBufferedBeforeIt() async throws {
        let world = try await LocalWorld(engine: FakeLocalEngine { _, emit in
            await emit(.append("wrong"))
            await emit(.replace("right"))
            await emit(.append("!"))
            return LocalTurnOutcome(finish: .complete)
        })
        world.startLocalChat()
        world.send("x")
        #expect(await world.idle())
        #expect(world.model.messages.last?.text == "right!")
    }

    @Test func emptyAndCutRepliesAreLabelled() async throws {
        let world = try await LocalWorld(engine: FakeLocalEngine { _, _ in LocalTurnOutcome(finish: .complete) })
        world.startLocalChat()
        world.send("one")
        #expect(await world.idle())
        #expect(world.model.messages.last?.localEnd == .empty)
        world.engine.setGenerate(FakeLocalEngine.reply("long", finish: .limit))
        world.send("two")
        #expect(await world.idle())
        #expect(world.model.messages.last?.localEnd == .limit)
        world.send("three")
        #expect(await world.idle())
        #expect(world.engine.requests.last?.messages.map(\.text) == ["two", "long", "three"], "a cut reply counts, an empty one does not")
    }

    // MARK: - Stop, retry and stale callbacks

    @Test func stopIsImmediateAndLateTextIsDropped() async throws {
        let started = Latch(), drain = Latch(), late = Latch()
        let world = try await LocalWorld(engine: FakeLocalEngine { _, emit in
            await emit(.append("partial"))
            started.open()
            await drain.wait()
            await emit(.append(" LATE"))
            late.open()
            throw CancellationError()
        })
        let first = world.startLocalChat()
        world.send("question")
        await started.wait()
        world.model.stop()
        let stopped = try #require(world.model.messages.last)
        #expect(stopped.text == "partial" && !stopped.isStreaming && stopped.localEnd == .stopped)
        #expect(world.model.isGenerating && world.model.isStoppingLocalReply, "the engine has not drained yet")
        let second = world.model.newConversation()
        #expect(second != first)
        drain.open()
        await late.wait()
        #expect(await world.idle())
        #expect(world.model.messages.isEmpty)
        let old = try #require(world.model.conversations.first { $0.id == first })
        #expect(old.messages.last?.text == "partial")
    }

    @Test func aStoppedReplyIsRetriedOnlyOnRequestAndNeverFedBack() async throws {
        let started = Latch()
        let world = try await LocalWorld(engine: FakeLocalEngine { _, emit in
            await emit(.append("partial"))
            started.open()
            try await Task.sleep(for: .seconds(60))
            return LocalTurnOutcome(finish: .complete)
        })
        world.startLocalChat()
        world.send("question")
        await started.wait()
        world.model.stop()
        #expect(await world.idle())
        #expect(world.engine.requests.count == 1)
        world.engine.setGenerate(FakeLocalEngine.reply("whole"))
        let reply = try #require(world.model.messages.last)
        #expect(world.model.canRetryLocalReply(reply))
        world.model.retryLocalReply(reply.id)
        #expect(await world.idle())
        #expect(world.model.messages.map(\.text) == ["question", "whole"])
        #expect(world.engine.requests.last?.messages.map(\.text) == ["question"])
    }

    @Test func tenStopsInARowLeaveACleanRuntime() async throws {
        let world = try await LocalWorld(engine: FakeLocalEngine { _, emit in
            for _ in 0..<1_000 {
                await emit(.append("x"))
                try await Task.sleep(for: .milliseconds(5))
            }
            return LocalTurnOutcome(finish: .complete)
        })
        world.startLocalChat()
        for round in 0..<10 {
            world.send("go \(round)")
            #expect(await waitUntil { world.engine.requests.count == round + 1 })
            world.model.stop()
            #expect(await world.idle())
        }
        #expect(world.engine.mostRunning == 1 && world.runtime.inUse == nil)
        #expect(world.model.messages.filter { $0.localEnd == .stopped }.count == 10)
    }

    // MARK: - Device conditions

    @Test(arguments: ["background", "heat", "memory"])
    func theAppInterruptsAndHoldsTheQueue(_ cause: String) async throws {
        let started = Latch()
        let world = try await LocalWorld(engine: FakeLocalEngine { _, emit in
            await emit(.append("partial"))
            started.open()
            try await Task.sleep(for: .seconds(60))
            return LocalTurnOutcome(finish: .complete)
        })
        world.startLocalChat()
        world.send("one")
        await started.wait()
        world.send("two")
        #expect(world.model.queuedMessages.count == 1)
        switch cause {
        case "background": world.model.sceneDidEnterBackground()
        case "heat": world.monitor.simulate { $0.thermal = .serious }
        default: world.monitor.simulateMemoryWarning()
        }
        #expect(world.model.messages.last?.localEnd?.rawValue == cause)
        #expect(await world.idle())
        #expect(await waitUntil { world.runtime.resident == nil }, "weights are freed")
        world.engine.setGenerate(FakeLocalEngine.reply("ok"))
        world.monitor.simulate { $0.thermal = .nominal }
        world.model.sceneDidBecomeActive()
        try await Task.sleep(for: .milliseconds(100))
        #expect(world.engine.requests.count == 1, "nothing is replayed or sent by itself")
        let queued = try #require(world.model.queuedMessages.first)
        #expect(world.model.heldMessages[queued.id] != nil)
        world.model.sendHeldMessage(queued)
        #expect(await world.idle())
        #expect(world.model.messages.last?.text == "ok" && world.engine.requests.last?.messages.map(\.text) == ["two"])
    }

    @Test func aHotDeviceKeepsTheDraft() async throws {
        let world = try await LocalWorld()
        world.startLocalChat()
        world.monitor.simulate { $0.thermal = .critical }
        world.send("keep me")
        #expect(world.model.draft == "keep me" && world.model.errorMessage != nil && world.model.messages.isEmpty)
        #expect(world.engine.calls.isEmpty)
    }

    @Test func lowPowerDoesNotDrainTheQueueByItself() async throws {
        let started = Latch(), finish = Latch()
        let world = try await LocalWorld(engine: FakeLocalEngine { _, emit in
            started.open()
            await finish.wait()
            await emit(.append("done"))
            return LocalTurnOutcome(finish: .complete)
        })
        world.startLocalChat()
        world.send("one")
        await started.wait()
        world.send("two")
        world.monitor.simulate { $0.lowPower = true }
        finish.open()
        #expect(await world.idle())
        #expect(world.model.messages.last?.text == "done", "a running reply may finish")
        #expect(world.engine.requests.count == 1 && world.model.heldMessages.count == 1)
    }

    @Test func aRefusedLoadIsNotRetried() async throws {
        let world = try await LocalWorld(entries: [FakePack.entry(headroom: 5_000_000_000)])
        world.monitor.simulate { $0.headroomBytes = 1_000 }
        world.startLocalChat()
        world.send("x")
        #expect(await world.idle())
        #expect(world.model.messages.last?.localEnd == .memory && world.engine.requests.isEmpty)
    }

    // MARK: - Never a server

    @Test func aLocalChatReopenedWithAServerActiveSendsNothingToIt() async throws {
        let world = try await LocalWorld()
        let id = world.startLocalChat()
        world.send("private")
        #expect(await world.idle())
        await world.manager.delete(world.entries[0])

        let runtime = LocalRuntimeCoordinator { _ in world.engine }
        let relaunched = LocalWorld.makeModel(base: world.base, manager: world.manager, runtime: runtime, monitor: world.monitor, defaults: world.defaults)
        relaunched.profiles = [world.server]
        relaunched.selectProfile(world.server.id)
        #expect(relaunched.activeProfile?.id == world.server.id)
        relaunched.openConversation(id)
        #expect(relaunched.currentLocalBinding == world.pack && relaunched.activeProfile == nil)
        #expect(relaunched.messages.map(\.text) == ["private", "Paris"], "deleting a model keeps its chats")
        relaunched.draft = "still private"
        relaunched.send()
        #expect(relaunched.draft == "still private" && relaunched.errorMessage?.contains("not installed") == true)
        relaunched.discoverModels()
        relaunched.refreshContextWindow()
        relaunched.refreshReasoningCapability()
        try await Task.sleep(for: .milliseconds(200))
        #expect(NetworkRecorder.requests.isEmpty)
        #expect(relaunched.activeProfileID == world.server.id, "the server choice is kept")
    }

    @Test func aServerChatDoesReachTheRecorder() async throws {
        // Proves the recorder would have seen a leak.
        let world = try await LocalWorld()
        world.model.newConversation()
        world.send("hello")
        #expect(await waitUntil { !NetworkRecorder.requests.isEmpty })
        world.model.stop()
        #expect(world.engine.calls.isEmpty)
    }

    @Test func movingALocalChatToAServerAsksFirst() async throws {
        let world = try await LocalWorld()
        let id = world.startLocalChat()
        world.send("private")
        #expect(await world.idle())
        world.model.selectProfile(world.server.id)
        #expect(world.model.pendingRemoteMove?.conversationID == id && world.model.currentLocalBinding == world.pack)
        world.model.confirmRemoteMove()
        #expect(world.model.currentLocalBinding == nil && world.model.activeProfile?.id == world.server.id)
        #expect(NetworkRecorder.requests.isEmpty, "moving alone sends nothing")
    }

    @Test func aQueuedMessageIsHeldWhenItsChatMoves() async throws {
        let started = Latch()
        let world = try await LocalWorld(engine: FakeLocalEngine { _, _ in
            started.open()
            try await Task.sleep(for: .seconds(60))
            return LocalTurnOutcome(finish: .complete)
        })
        let local = world.startLocalChat()
        world.send("one")
        await started.wait()
        world.send("queued for this device")
        let index = try #require(world.model.conversations.firstIndex { $0.id == local })
        world.model.conversations[index].localBinding = nil
        world.model.conversations[index].profileID = world.server.id
        world.model.stop()
        #expect(await world.idle())
        try await Task.sleep(for: .milliseconds(100))
        #expect(world.model.queuedMessages.count == 1 && world.model.heldMessages.count == 1)
        #expect(NetworkRecorder.requests.isEmpty)
    }

    @Test func aRelaunchLabelsAnUnfinishedLocalReplyWithoutChangingItsText() async throws {
        let world = try await LocalWorld()
        var conversation = MobileConversation(profileID: nil)
        conversation.localBinding = world.pack
        var reply = MobileChatMessage(role: .assistant, text: "half", isStreaming: true)
        reply.localModel = world.pack
        conversation.messages = [MobileChatMessage(role: .user, text: "q"), reply]
        let store = MobileConversationStore(directory: world.base.appending(path: "Relaunch"))
        try store.save(conversation)
        let loaded = try #require(store.loadAll().first?.messages.last)
        #expect(loaded.text == "half" && loaded.localEnd == .relaunch && !loaded.isStreaming)
        #expect(MobileAppModel.localPrompt(from: [MobileChatMessage(role: .user, text: "q"), loaded, MobileChatMessage(role: .user, text: "next")]).map(\.text) == ["next"])
    }

    // MARK: - Text only

    @Test func toolsAgentAndGraphStayOffAndServerChoicesAreKept() async throws {
        let world = try await LocalWorld(engine: FakeLocalEngine(FakeLocalEngine.reply(#"<tool_call>{"name":"web_search","arguments":{"query":"x"}}</tool_call>"#)))
        world.model.toolsEnabled = true
        world.model.agentEnabled = true
        world.startLocalChat()
        world.send("search the web")
        #expect(await world.idle())
        let reply = try #require(world.model.messages.last)
        #expect(reply.toolActivities.isEmpty && reply.text.contains("tool_call"), "text that looks like a call stays text")
        #expect(world.model.toolsEnabled && world.model.agentEnabled)
        world.send("/graph run compare a and b")
        #expect(world.model.errorMessage == LocalCapabilities.graphUnavailable && world.engine.requests.count == 1)
        world.model.errorMessage = nil
        world.model.draftAttachments = [MobileAttachment(data: Data([1]))]
        world.send("what is this?")
        #expect(world.model.errorMessage == LocalCapabilities.imagesUnavailable && world.model.draft == "what is this?")
        #expect(NetworkRecorder.requests.isEmpty)
    }

    // MARK: - Apple's states and the opt-in switch

    @Test(arguments: [SystemModelAvailability.needsNewerOS, .deviceNotEligible, .notEnabled, .preparing, .unknown])
    func anUnusableAppleModelExplainsItselfAndKeepsTheDraft(_ state: SystemModelAvailability) async throws {
        let world = try await LocalWorld()
        world.model.checkSystemModel = { state }
        world.startLocalChat(.appleSystem)
        world.send("hi")
        #expect(world.model.errorMessage?.contains(state.title) == true && world.model.draft == "hi")
        #expect(world.engine.calls.isEmpty && NetworkRecorder.requests.isEmpty)
    }

    @Test func turningDownloadedModelsOffKeepsChatsAndStopsUse() async throws {
        let world = try await LocalWorld()
        world.startLocalChat()
        world.send("one")
        #expect(await world.idle())
        world.manager.experimentalEnabled = false
        world.send("two")
        #expect(world.model.errorMessage?.contains("are off") == true)
        #expect(world.model.messages.count == 2 && world.store.condition(of: world.entries[0]) == .installed)
    }

    @Test func aServerOnlyUserStartsNothing() async throws {
        let base = temporaryFolder("ServerOnly")
        let store = LocalModelStore(root: base.appending(path: "Models"))
        var checks = 0
        let runtime = LocalRuntimeCoordinator { _ in Issue.record("made an engine"); return nil }
        let manager = LocalModelManager(catalog: LocalModelCatalog(version: 1, entries: []), store: store, transfer: FakeTransfer { _, _, _, _ in Issue.record("downloaded") }, defaults: UserDefaults(suiteName: UUID().uuidString)!)
        let model = LocalWorld.makeModel(base: base, manager: manager, runtime: runtime, monitor: LocalResourceMonitor(usesSystem: false), defaults: UserDefaults(suiteName: UUID().uuidString)!)
        model.checkSystemModel = { checks += 1; return .ready }
        model.sceneDidEnterBackground()
        model.sceneDidBecomeActive()
        #expect(checks == 0 && !store.exists && runtime.phase == .idle && !manager.experimentalEnabled)
    }

    @Test func deletingTheModelInUseStopsAndFreesItFirst() async throws {
        let started = Latch(), drain = Latch()
        let world = try await LocalWorld(engine: FakeLocalEngine { _, _ in
            started.open()
            await drain.wait()
            throw CancellationError()
        })
        world.startLocalChat()
        world.send("x")
        await started.wait()
        let directory = world.store.installedDirectory(world.entries[0])
        world.engine.setUnload { #expect(FileManager.default.fileExists(atPath: directory.path), "files outlive the weights") }
        let deletion = Task { await world.manager.delete(world.entries[0]) }
        try await Task.sleep(for: .milliseconds(100))
        #expect(FileManager.default.fileExists(atPath: directory.path), "not while the engine still reads them")
        drain.open()
        await deletion.value
        #expect(world.engine.calls.last == "unload" && !FileManager.default.fileExists(atPath: directory.path))
        #expect(world.model.messages.last?.localEnd == .stopped)
    }

    @Test func switchingModelsFreesTheOldOne() async throws {
        let world = try await LocalWorld(installed: 2)
        world.startLocalChat()
        world.send("x")
        #expect(await world.idle())
        world.model.selectLocalModel(world.entries[1].binding)
        #expect(await waitUntil { world.runtime.resident == nil })
        world.send("y")
        #expect(await world.idle())
        #expect(world.runtime.resident == world.entries[1].binding && world.engine.mostRunning == 1)
    }
}
