import Foundation
import Testing
@testable import LLMTUIiOS

/// Replies that end early, memory reads after attachment text, and chats that
/// cannot be deleted. The model server is scripted and nothing leaves the test.
@MainActor @Suite(.serialized)
struct ReplySafetyTests {
    private func withModel(agent: Bool = false, _ body: (MobileAppModel, URL) async throws -> Void) async throws {
        let base = FileManager.default.temporaryDirectory.appending(path: "ReplySafetyTests-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: base) }
        let configuration = URLSessionConfiguration.ephemeral
        configuration.protocolClasses = [EndingStubProtocol.self]
        let model = MobileAppModel(
            conversationStore: MobileConversationStore(directory: base.appending(path: "Conversations")),
            documentStore: DocumentStore(root: base.appending(path: "Attachments")),
            runtime: MobileChatRuntime(session: URLSession(configuration: configuration)),
            graphStore: TaskGraphStore(directory: base.appending(path: "TaskGraphs"))
        )
        let provider = MobileProviderProfile(model: "test-model", contextWindow: 32_768)
        model.profiles = [provider]
        model.activeProfileID = provider.id
        model.toolsEnabled = true
        model.setExecutionMode(agent ? .agent : .chat)
        _ = model.newConversation()
        try await body(model, base)
    }

    private func ask(_ model: MobileAppModel, _ replies: [String]) async -> MobileChatMessage? {
        EndingStubProtocol.set(replies)
        model.draft = "Go on."
        model.send()
        #expect(await waitUntil { !model.isGenerating })
        return model.messages.last
    }

    // MARK: Replies that end early

    @Test func aReplyCutOffAtTheLimitSaysSo() async throws {
        try await withModel { model, _ in
            let cut = await ask(model, [EndingStubProtocol.text("Half of the ans", finish: "length")])
            #expect(cut?.text == "Half of the ans")
            #expect(cut?.localEnd == .cutOff)
            let whole = await ask(model, [EndingStubProtocol.text("The whole answer.", finish: "stop")])
            #expect(whole?.localEnd == nil)
            // The mark is not part of what the model sees later.
            #expect(!EndingStubProtocol.bodies().last!.contains("cut off before its end"))
        }
    }

    @Test func aBrokenStreamIsAnErrorAndItsTextIsMarked() async throws {
        try await withModel { model, _ in
            let partial = await ask(model, [EndingStubProtocol.text("Half of", finish: nil, done: false)])
            #expect(partial?.text == "Half of")
            #expect(partial?.localEnd == .cutOff)
            #expect(model.errorMessage != nil)
        }
    }

    @Test func noToolRunsFromACutOffReply() async throws {
        try await withModel { model, _ in
            let reply = await ask(model, [
                EndingStubProtocol.call("local_context", "{}", finish: "length"),
                EndingStubProtocol.text("Not asked for.", finish: "stop")
            ])
            #expect(EndingStubProtocol.bodies().count == 1)
            #expect(reply?.role == .user) // The empty reply is gone,
            #expect(model.errorMessage != nil) // and the error says why.
        }
    }

    @Test func aCutOffAnswerNeverPassesTheAgentCheck() async throws {
        try await withModel(agent: true) { model, _ in
            let plan = EndingStubProtocol.text(#"{"goal":"g","criteria":["is complete"],"steps":[]}"#, finish: "stop")
            let met = EndingStubProtocol.text(#"{"complete":true,"met":[1],"missing":[],"feedback":""}"#, finish: "stop")
            let reply = await ask(model, [plan] + Array(repeating: [EndingStubProtocol.text("Half", finish: "length"), met], count: 12).flatMap { $0 })
            let run = try #require(reply?.agentRun)
            #expect(run.stopReason == .passLimit)
            #expect(run.checks.allSatisfy { !$0.complete })
            #expect(reply?.localEnd == .cutOff)
        }
    }

    @Test func aCutOffVerdictDoesNotCount() async throws {
        try await withModel(agent: true) { model, _ in
            let reply = await ask(model, [
                EndingStubProtocol.text(#"{"goal":"g","criteria":["is complete"],"steps":[]}"#, finish: "stop"),
                EndingStubProtocol.text("Answer.", finish: "stop"),
                EndingStubProtocol.text(#"{"complete":true,"met":[1],"missing":[],"feedback":""}"#, finish: "length")
            ])
            #expect(reply?.agentRun?.stopReason == .unverified)
        }
    }

    // MARK: Memory after attachment text

    @Test func readingMemoriesAsksOnceAttachmentTextWasRead() async throws {
        try await withModel { model, _ in
            let wasEnabled = MobileMemoryStore.isEnabled, mode = MobileToolApprovalMode.current
            UserDefaults.standard.set(true, forKey: MobileMemoryStore.enabledKey)
            UserDefaults.standard.set(MobileToolApprovalMode.never.rawValue, forKey: MobileToolApprovalMode.storageKey)
            defer {
                UserDefaults.standard.set(wasEnabled, forKey: MobileMemoryStore.enabledKey)
                UserDefaults.standard.set(mode.rawValue, forKey: MobileToolApprovalMode.storageKey)
            }
            _ = await ask(model, [EndingStubProtocol.text("Hello.", finish: "stop")])
            let reply = try #require(model.messages.last?.id)
            for (name, arguments) in [("memory_list", "{}"), ("memory_search", #"{"query":"city"}"#)] {
                let call = ToolCall(id: "c", name: name, arguments: arguments)
                // A clean reply does not ask.
                model.documentContentInTurn = false
                #expect(try await model.execute(call, assistantID: reply) != MobileAppModel.rejectedOutput)

                model.documentContentInTurn = true
                let running = Task { try await model.execute(call, assistantID: reply) }
                #expect(await waitUntil { model.pendingToolApproval != nil }, "\(name)")
                #expect(model.pendingToolApproval?.name == name)
                model.resolveApproval(false)
                #expect(try await running.value == MobileAppModel.rejectedOutput)
                #expect(model.messages.last?.toolActivities.last?.status == .rejected)
            }
            // The next reply starts clean.
            _ = await ask(model, [EndingStubProtocol.text("Again.", finish: "stop")])
            #expect(!model.documentContentInTurn)
        }
    }

    // MARK: Deleting a chat

    @Test func aChatThatCannotBeDeletedStaysListed() async throws {
        try await withModel { model, base in
            _ = await ask(model, [EndingStubProtocol.text("Hello.", finish: "stop")])
            let id = try #require(model.currentConversationID)
            let folder = base.appending(path: "Conversations")
            try FileManager.default.setAttributes([.posixPermissions: 0o500], ofItemAtPath: folder.path)
            model.deleteConversation(id)
            #expect(model.conversations.contains { $0.id == id })
            #expect(model.errorMessage != nil)

            try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: folder.path)
            #expect(MobileConversationStore(directory: folder).loadAll().map(\.id) == [id])
            model.errorMessage = nil
            model.deleteConversation(id)
            #expect(model.errorMessage == nil)
            #expect(!model.conversations.contains { $0.id == id })
            #expect(MobileConversationStore(directory: folder).loadAll().isEmpty)
            // A save that comes late does not bring it back.
            model.persistConversation(id)
            #expect(MobileConversationStore(directory: folder).loadAll().isEmpty)
        }
    }

    @Test func aChatWhoseFileIsGoneCanBeDeleted() async throws {
        try await withModel { model, base in
            _ = await ask(model, [EndingStubProtocol.text("Hello.", finish: "stop")])
            let id = try #require(model.currentConversationID)
            try FileManager.default.removeItem(at: base.appending(path: "Conversations"))
            model.deleteConversation(id)
            #expect(!model.conversations.contains { $0.id == id })
            #expect(model.errorMessage == nil)
        }
    }
}

/// A scripted model server private to `ReplySafetyTests`.
nonisolated final class EndingStubProtocol: URLProtocol, @unchecked Sendable {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var replies: [String] = []
    nonisolated(unsafe) private static var captured: [String] = []

    static func set(_ texts: [String]) { lock.withLock { replies = texts; captured = [] } }
    static func bodies() -> [String] { lock.withLock { captured } }

    static func text(_ text: String, finish: String?, done: Bool = true) -> String {
        event(["content": text], finish: finish, done: done)
    }

    static func call(_ name: String, _ arguments: String, finish: String) -> String {
        event(["tool_calls": [["index": 0, "id": "c1", "function": ["name": name, "arguments": arguments]] as [String: Any]]], finish: finish, done: true)
    }

    private static func event(_ delta: [String: Any], finish: String?, done: Bool) -> String {
        var choice: [String: Any] = ["delta": delta]
        choice["finish_reason"] = finish
        let data = try! JSONSerialization.data(withJSONObject: ["choices": [choice]])
        return "data: \(String(decoding: data, as: UTF8.self))\n\n" + (done ? "data: [DONE]\n\n" : "")
    }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        var data = request.httpBody ?? Data()
        if let stream = request.httpBodyStream {
            stream.open(); defer { stream.close() }
            var buffer = [UInt8](repeating: 0, count: 16_384)
            while case let count = stream.read(&buffer, maxLength: buffer.count), count > 0 { data.append(contentsOf: buffer.prefix(count)) }
        }
        let reply = Self.lock.withLock {
            Self.captured.append(String(decoding: data, as: UTF8.self))
            return Self.replies.isEmpty ? "" : Self.replies.removeFirst()
        }
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: "HTTP/1.1", headerFields: ["Content-Type": "text/event-stream"])!, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(reply.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}
