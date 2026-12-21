import Foundation
import Network
import Testing
@testable import LLMTUIiOS

/// A loopback HTTP server that plays scripted provider replies over real
/// sockets, so the production URLSession transport and the stream decoder in
/// `MobileChatRuntime` run unchanged. Each request takes the next reply.
nonisolated final class ProviderFixtureServer: @unchecked Sendable {
    enum Reply: Sendable {
        /// A complete response with a Content-Length.
        case http(status: Int, body: String, contentType: String = "application/json")
        /// A 200 event stream written as separate socket writes, then the
        /// connection closes. Whether it ends properly is up to the pieces.
        case raw([Data])
        /// Reads the request and never answers.
        case stall
        /// Streams these pieces, then keeps the connection open, silent.
        case partial([String])
        /// Writes this event every few milliseconds until the client
        /// disconnects or `limit` writes have gone out.
        case drip(String, limit: Int)
        /// `raw` from text pieces.
        static func stream(_ pieces: [String]) -> Reply { .raw(pieces.map { Data($0.utf8) }) }
    }

    struct Seen: Sendable {
        let head: String
        let body: Data
        var path: String { head.split(separator: " ").dropFirst().first.map(String.init) ?? "" }
        func header(_ name: String) -> String? {
            head.components(separatedBy: "\r\n").first { $0.lowercased().hasPrefix(name.lowercased() + ":") }
                .map { String($0.drop(while: { $0 != ":" }).dropFirst()).trimmingCharacters(in: .whitespaces) }
        }
        var json: [String: Any] { (try? JSONSerialization.jsonObject(with: body)) as? [String: Any] ?? [:] }
    }

    private let queue = DispatchQueue(label: "ProviderFixtureServer")
    private let lock = NSLock()
    private var listener: NWListener?
    private var replies: [Reply]
    private var seen: [Seen] = []
    private var held: [NWConnection] = []

    init(_ replies: [Reply]) { self.replies = replies }

    var requests: [Seen] { lock.withLock { seen } }

    func start() async throws -> UInt16 {
        let parameters = NWParameters.tcp
        parameters.requiredLocalEndpoint = .hostPort(host: .ipv4(.loopback), port: .any)
        let listener = try NWListener(using: parameters)
        self.listener = listener
        listener.newConnectionHandler = { [weak self] connection in
            guard let self else { connection.cancel(); return }
            connection.start(queue: self.queue)
            self.receive(connection, buffer: Data())
        }
        return try await withCheckedThrowingContinuation { continuation in
            listener.stateUpdateHandler = { state in
                switch state {
                case .ready:
                    listener.stateUpdateHandler = nil
                    if let port = listener.port { continuation.resume(returning: port.rawValue) }
                    else { continuation.resume(throwing: URLError(.cannotConnectToHost)) }
                case .failed(let error):
                    listener.stateUpdateHandler = nil
                    continuation.resume(throwing: error)
                default: break
                }
            }
            listener.start(queue: queue)
        }
    }

    func stop() {
        listener?.cancel()
        let open = lock.withLock { () -> [NWConnection] in defer { held = [] }; return held }
        open.forEach { $0.cancel() }
    }

    private func receive(_ connection: NWConnection, buffer: Data) {
        connection.receive(minimumIncompleteLength: 1, maximumLength: 1 << 20) { [weak self] data, _, done, error in
            guard let self, error == nil else { connection.cancel(); return }
            var buffer = buffer
            buffer.append(data ?? Data())
            if let split = buffer.range(of: Data("\r\n\r\n".utf8)) {
                let head = String(decoding: buffer[..<split.lowerBound], as: UTF8.self)
                let size = head.components(separatedBy: "\r\n")
                    .first { $0.lowercased().hasPrefix("content-length:") }
                    .flatMap { Int($0.split(separator: ":", maxSplits: 1).last?.trimmingCharacters(in: .whitespaces) ?? "") } ?? 0
                let body = Data(buffer[split.upperBound...])
                if body.count >= size {
                    self.respond(connection, seen: Seen(head: head, body: Data(body.prefix(size))))
                    return
                }
            }
            if done { connection.cancel() } else { self.receive(connection, buffer: buffer) }
        }
    }

    private func respond(_ connection: NWConnection, seen request: Seen) {
        let reply = lock.withLock { () -> Reply in
            seen.append(request)
            return replies.isEmpty ? .http(status: 500, body: #"{"error":"no scripted reply"}"#) : replies.removeFirst()
        }
        switch reply {
        case .http(let status, let body, let contentType):
            let data = Data(body.utf8)
            let head = "HTTP/1.1 \(status) Scripted\r\nContent-Type: \(contentType)\r\nContent-Length: \(data.count)\r\nConnection: close\r\n\r\n"
            connection.send(content: Data(head.utf8) + data, completion: .contentProcessed { _ in connection.cancel() })
        case .raw(let pieces):
            let head = "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nCache-Control: no-cache\r\nConnection: close\r\n\r\n"
            send([Data(head.utf8)] + pieces, on: connection)
        case .stall:
            lock.withLock { held.append(connection) }
        case .partial(let pieces):
            lock.withLock { held.append(connection) }
            let head = "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nCache-Control: no-cache\r\nConnection: close\r\n\r\n"
            send([Data(head.utf8)] + pieces.map { Data($0.utf8) }, on: connection, close: false)
        case .drip(let event, let limit):
            let head = "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nCache-Control: no-cache\r\nConnection: close\r\n\r\n"
            connection.send(content: Data(head.utf8), completion: .contentProcessed { [weak self] _ in self?.drip(Data(event.utf8), left: limit, on: connection) })
        }
    }

    private func drip(_ event: Data, left: Int, on connection: NWConnection) {
        guard left > 0 else { connection.cancel(); return }
        connection.send(content: event, completion: .contentProcessed { [weak self] error in
            guard error == nil, let self else { connection.cancel(); return }
            self.queue.asyncAfter(deadline: .now() + .milliseconds(2)) { self.drip(event, left: left - 1, on: connection) }
        })
    }

    private func send(_ pieces: [Data], on connection: NWConnection, close: Bool = true) {
        guard let first = pieces.first else { if close { connection.cancel() }; return }
        connection.send(content: first, completion: .contentProcessed { [weak self] error in
            guard error == nil, let self else { connection.cancel(); return }
            self.queue.asyncAfter(deadline: .now() + .milliseconds(5)) { self.send(Array(pieces.dropFirst()), on: connection, close: close) }
        })
    }
}

/// The provider protocol over real loopback sockets: streaming, fragments,
/// reasoning, tool calls, HTTP errors, broken streams and cancellation, then
/// the same failures as the chat sees them.
@MainActor @Suite(.serialized)
struct ProviderProtocolTests {
    static let key = "fixture-secret-key-4711"

    static func event(_ object: [String: Any]) -> String {
        "data: " + String(decoding: try! JSONSerialization.data(withJSONObject: object), as: UTF8.self) + "\n\n"
    }

    static func delta(_ delta: [String: Any], finish: String? = nil) -> String {
        event(["id": "chatcmpl-1", "object": "chat.completion.chunk", "model": "fixture",
               "choices": [["index": 0, "delta": delta, "finish_reason": finish as Any? ?? NSNull()]]])
    }

    static func text(_ text: String) -> [String] {
        [delta(["role": "assistant", "content": text]), delta([:], finish: "stop"), "data: [DONE]\n\n"]
    }

    private func runtime() -> MobileChatRuntime {
        MobileChatRuntime(session: URLSession(configuration: .ephemeral))
    }

    private func profile(_ port: UInt16) -> MobileProviderProfile {
        MobileProviderProfile(type: .openAICompatible, baseURL: "http://127.0.0.1:\(port)/v1", model: "fixture-model", contextWindow: 32_768)
    }

    private func turn(_ port: UInt16, deltas: Recorder? = nil, reasoning: Recorder? = nil) async throws -> ChatTurnResult {
        try await runtime().streamTurn(
            profile: profile(port), apiKey: Self.key,
            messages: [["role": "user", "content": "hello"]], tools: nil, reasoning: .automatic,
            onReasoning: { await reasoning?.add($0) },
            onDelta: { await deltas?.add($0) }
        )
    }

    actor Recorder {
        private(set) var parts: [String] = []
        func add(_ part: String) { parts.append(part) }
    }

    // MARK: Runtime over sockets

    @Test func modelsAreListedFromALlamaCppRouterCatalog() async throws {
        let catalog = #"{"data":[{"id":"ggml-org/LFM3-Omni-2B-GGUF:Q8_0","object":"model","status":{"value":"loaded"}},{"id":"AtomicChat/Qwen4-35B-A3B-Uncensored-GGUF:IQ2_XXS","object":"model","status":{"value":"loaded","args":["--ctx-size","32768"]}}]}"#
        let server = ProviderFixtureServer([.http(status: 200, body: catalog)])
        let port = try await server.start()
        defer { server.stop() }
        let models = try await runtime().discoverModels(profile: profile(port), apiKey: Self.key)
        #expect(models == ["AtomicChat/Qwen4-35B-A3B-Uncensored-GGUF:IQ2_XXS", "ggml-org/LFM3-Omni-2B-GGUF:Q8_0"])
        let request = try #require(server.requests.first)
        #expect(request.path == "/v1/models")
        #expect(request.header("Authorization") == "Bearer \(Self.key)")
    }

    @Test func aStreamSplitAcrossWritesAndInsideCharactersIsReassembled() async throws {
        // Every event arrives in 7-byte socket writes, so lines are cut in
        // the middle of their JSON and a two-byte (ý, á) and a four-byte
        // (🙂) character are split between writes.
        // Written by hand: JSONSerialization may escape non-ASCII text,
        // which would leave no multi-byte character to split.
        func literal(_ field: String, _ value: String) -> String {
            #"data: {"choices":[{"index":0,"delta":{"\#(field)":"\#(value)"},"finish_reason":null}]}"# + "\n\n"
        }
        let events = [literal("reasoning_content", "Greeting "), literal("reasoning_content", "in Czech."),
                      literal("content", "Dobrý den 🙂, "), literal("content", "jak se máte?"),
                      Self.delta([:], finish: "stop"),
                      Self.event(["choices": [] as [Any], "usage": ["prompt_tokens": 12, "completion_tokens": 9]]),
                      "data: [DONE]\n\n"]
        let bytes = Data(events.joined().utf8)
        let raw = [UInt8](bytes)
        let insideY = try #require(raw.firstIndex(of: 0xC3)) + 1          // between the two bytes of ý
        let insideSmile = try #require(raw.firstIndex(of: 0xF0)) + 2      // in the middle of 🙂
        let cuts = (Set(stride(from: 7, to: raw.count, by: 7)).union([insideY, insideSmile])).sorted()
        let pieces = zip([0] + cuts, cuts + [raw.count]).map { bytes.subdata(in: $0..<$1) }
        #expect(pieces.contains { String(data: $0, encoding: .utf8) == nil }, "some write ends inside a character")
        let server = ProviderFixtureServer([.raw(pieces)])
        let port = try await server.start()
        defer { server.stop() }
        let deltas = Recorder(), thoughts = Recorder()
        let result = try await turn(port, deltas: deltas, reasoning: thoughts)
        #expect(result.text == "Dobrý den 🙂, jak se máte?")
        #expect(result.reasoning == "Greeting in Czech.")
        #expect(await deltas.parts.joined() == result.text)
        #expect(await thoughts.parts.joined() == result.reasoning)
        #expect(result.toolCalls.isEmpty)
        #expect(result.usage == TokenUsage(prompt: 12, completion: 9))
    }

    @Test func toolCallArgumentsSpreadOverChunksKeepTheirIDsAndOrder() async throws {
        let pieces = [
            Self.delta(["tool_calls": [["index": 0, "id": "call_brno", "type": "function", "function": ["name": "get_time", "arguments": ""]]]]),
            Self.delta(["tool_calls": [["index": 0, "function": ["arguments": "{\"ci"]]]]),
            Self.delta(["tool_calls": [["index": 1, "id": "call_tokyo", "type": "function", "function": ["name": "get_time", "arguments": "{\"city\":"]]]]),
            Self.delta(["tool_calls": [["index": 0, "function": ["arguments": "ty\":\"Brno\"}"]]]]),
            Self.delta(["tool_calls": [["index": 1, "function": ["arguments": "\"Tokyo\"}"]]]]),
            Self.delta([:], finish: "tool_calls"),
            "data: [DONE]\n\n"
        ]
        let server = ProviderFixtureServer([.stream(pieces)])
        let port = try await server.start()
        defer { server.stop() }
        let result = try await turn(port)
        #expect(result.toolCalls.map(\.id) == ["call_brno", "call_tokyo"])
        #expect(result.toolCalls.map(\.name) == ["get_time", "get_time"])
        #expect(result.toolCalls.map(\.arguments) == [#"{"city":"Brno"}"#, #"{"city":"Tokyo"}"#])
    }

    @Test func httpErrorsCarryTheirStatusAndNeverTheKey() async throws {
        let statuses = [400, 401, 403, 404, 429, 500, 503]
        let server = ProviderFixtureServer(statuses.map { .http(status: $0, body: #"{"error":{"message":"scripted \#($0)"}}"#) })
        let port = try await server.start()
        defer { server.stop() }
        for status in statuses {
            do {
                _ = try await turn(port)
                Issue.record("HTTP \(status) was accepted")
            } catch MobileChatError.server(let code, let detail) {
                #expect(code == status)
                #expect(detail.contains("scripted \(status)"))
                let shown = MobileChatError.server(code, detail).localizedDescription
                #expect(shown.hasPrefix("Provider error \(status)"))
                #expect(!shown.contains(Self.key))
            }
        }
        #expect(server.requests.count == statuses.count)
        #expect(server.requests.allSatisfy { $0.header("Authorization") == "Bearer \(Self.key)" })
    }

    @Test func aMalformedChunkFailsTheTurn() async throws {
        let server = ProviderFixtureServer([.stream([Self.delta(["content": "Hel"]), "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}\n\n", "data: [DONE]\n\n"])])
        let port = try await server.start()
        defer { server.stop() }
        await #expect(throws: MobileChatError.self) { _ = try await turn(port) }
    }

    @Test func aStreamThatEndsWithoutFinishingIsAnErrorNotAnAnswer() async throws {
        // The connection closes after some text: no finish_reason, no [DONE].
        let server = ProviderFixtureServer([.stream([Self.delta(["content": "The answer is "]), Self.delta(["content": "forty"])])])
        let port = try await server.start()
        defer { server.stop() }
        await #expect(throws: (any Error).self) { _ = try await turn(port) }
    }

    @Test func aFinishReasonWithoutDoneIsAComplete() async throws {
        let server = ProviderFixtureServer([.stream([Self.delta(["content": "Done."]), Self.delta([:], finish: "stop")])])
        let port = try await server.start()
        defer { server.stop() }
        #expect(try await turn(port).text == "Done.")
    }

    @Test func aToolCallCutByTheLengthLimitIsRejected() async throws {
        let server = ProviderFixtureServer([.stream([
            Self.delta(["tool_calls": [["index": 0, "id": "c1", "function": ["name": "web_fetch", "arguments": "{\"url\":\"https://exa"]]]]),
            Self.delta([:], finish: "length"), "data: [DONE]\n\n"
        ])])
        let port = try await server.start()
        defer { server.stop() }
        await #expect(throws: MobileChatError.self) { _ = try await turn(port) }
    }

    @Test func anEmptyStreamIsAnEmptyAnswer() async throws {
        let server = ProviderFixtureServer([.stream([Self.delta([:], finish: "stop"), "data: [DONE]\n\n"])])
        let port = try await server.start()
        defer { server.stop() }
        let result = try await turn(port)
        #expect(result.text.isEmpty && result.toolCalls.isEmpty)
    }

    @Test func cancellingAStalledRequestEndsItAndTheNextRequestWorks() async throws {
        let server = ProviderFixtureServer([.stall, .stream(Self.text("Back again."))])
        let port = try await server.start()
        defer { server.stop() }
        let stalled = Task { try await turn(port) }
        #expect(await waitUntil(timeout: .seconds(10)) { server.requests.count == 1 })
        let clock = ContinuousClock(), started = clock.now
        stalled.cancel()
        let outcome = await stalled.result
        #expect(clock.now - started < .seconds(5))
        guard case .failure(let error) = outcome else { Issue.record("a cancelled request returned an answer"); return }
        #expect(error is CancellationError || (error as? URLError)?.code == .cancelled)
        #expect(try await turn(port).text == "Back again.")
    }

    @Test func aRefusedConnectionIsReported() async throws {
        let server = ProviderFixtureServer([])
        let port = try await server.start()
        server.stop()
        try await Task.sleep(for: .milliseconds(100))
        await #expect(throws: URLError.self) { _ = try await turn(port) }
        #expect(server.requests.isEmpty)
    }

    // MARK: As the chat sees it

    private func makeModel(_ port: UInt16) -> MobileAppModel {
        let base = FileManager.default.temporaryDirectory.appending(path: "ProviderProtocol-\(UUID().uuidString)")
        let model = MobileAppModel(
            conversationStore: MobileConversationStore(directory: base.appending(path: "Conversations")),
            documentStore: DocumentStore(root: base.appending(path: "Attachments")),
            runtime: runtime(),
            graphStore: TaskGraphStore(directory: base.appending(path: "TaskGraphs"))
        )
        let provider = profile(port)
        model.profiles = [provider]
        model.activeProfileID = provider.id
        model.toolsEnabled = false
        model.setExecutionMode(.chat)
        _ = model.newConversation()
        return model
    }

    private func send(_ model: MobileAppModel, _ text: String) async {
        model.draft = text
        model.send()
        #expect(await waitUntil { !model.isGenerating })
    }

    private func messages(_ model: MobileAppModel) -> [MobileChatMessage] {
        model.conversations.first { $0.id == model.currentConversationID }?.messages ?? []
    }

    @Test func aServerErrorIsShownAndTheNextMessageStillWorks() async throws {
        let server = ProviderFixtureServer([.http(status: 503, body: #"{"error":"loading model"}"#), .stream(Self.text("Hello there."))])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        await send(model, "Hi")
        #expect(model.errorMessage?.contains("Provider error 503") == true)
        #expect(messages(model).map(\.role) == [.user], "an empty failed reply is removed")
        model.errorMessage = nil
        await send(model, "Hi again")
        #expect(model.errorMessage == nil)
        #expect(messages(model).last?.text == "Hello there.")
        #expect(messages(model).allSatisfy { !$0.isStreaming })
        // The second request carries the whole conversation so far.
        let history = server.requests.last?.json["messages"] as? [[String: Any]] ?? []
        #expect(history.compactMap { $0["content"] as? String }.suffix(2) == ["Hi", "Hi again"])
    }

    @Test func aStreamCutMidReplyKeepsTheTextAndReportsTheFailure() async throws {
        let server = ProviderFixtureServer([.stream([Self.delta(["content": "Partial "]), Self.delta(["content": "answer"])])])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        await send(model, "Tell me")
        #expect(model.errorMessage != nil)
        let reply = try #require(messages(model).last)
        #expect(reply.role == .assistant && reply.text.hasPrefix("Partial answer"))
        #expect(!reply.isStreaming)
    }

    @Test func multiTurnHistoryIsSentInOrder() async throws {
        let server = ProviderFixtureServer([.stream(Self.text("Noted: 42.")), .stream(Self.text("It was 42."))])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        await send(model, "Remember the number 42.")
        await send(model, "Which number?")
        let sent = (server.requests.last?.json["messages"] as? [[String: Any]] ?? []).filter { $0["role"] as? String != "system" }
        #expect(sent.map { $0["role"] as? String } == ["user", "assistant", "user"])
        #expect(sent.map { $0["content"] as? String } == ["Remember the number 42.", "Noted: 42.", "Which number?"])
        #expect(messages(model).map(\.text) == ["Remember the number 42.", "Noted: 42.", "Which number?", "It was 42."])
    }

    @Test func stoppingAReplyThenSendingAgainWorks() async throws {
        let server = ProviderFixtureServer([.stall, .stream(Self.text("Fresh reply."))])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        model.draft = "Slow question"
        model.send()
        #expect(await waitUntil(timeout: .seconds(10)) { server.requests.count == 1 })
        model.stop()
        #expect(await waitUntil { !model.isGenerating })
        #expect(model.errorMessage == nil, "Stop before the reply began showed: \(model.errorMessage ?? "")")
        #expect(messages(model).last?.text.hasSuffix("Stopped.") == true)
        #expect(messages(model).allSatisfy { !$0.isStreaming })
        await send(model, "Next question")
        #expect(messages(model).last?.text == "Fresh reply.")
        #expect(server.requests.count == 2)
    }

    /// Stop while text is streaming: URLSession ends the stream with
    /// URLError.cancelled, which must read as a stop, not as a failure.
    @Test func stoppingWhileTextStreamsIsAStopNotAnError() async throws {
        let server = ProviderFixtureServer([.partial([Self.delta(["content": "Rivers of Europe begin "])]), .stream(Self.text("Fresh reply."))])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        model.draft = "Write an essay"
        model.send()
        #expect(await waitUntil(timeout: .seconds(10)) { messages(model).last?.text.contains("Rivers") == true })
        model.stop()
        #expect(await waitUntil { !model.isGenerating })
        #expect(model.errorMessage == nil, "Stop showed an error: \(model.errorMessage ?? "")")
        let reply = try #require(messages(model).last)
        #expect(reply.text.hasPrefix("Rivers of Europe begin"))
        #expect(reply.text.hasSuffix("Stopped."))
        #expect(!reply.isStreaming)
        await send(model, "Next")
        #expect(model.errorMessage == nil)
        #expect(messages(model).last?.text == "Fresh reply.")
    }

    /// Stop while the server is still writing: the cancel lands in the
    /// middle of a transfer, not during a silence.
    @Test func stoppingDuringAContinuousStreamIsAStop() async throws {
        for round in 1...5 {
            let server = ProviderFixtureServer([.drip(Self.delta(["content": "word "]), limit: 20_000), .stream(Self.text("Fresh reply."))])
            let port = try await server.start()
            defer { server.stop() }
            let model = makeModel(port)
            model.draft = "Count forever"
            model.send()
            #expect(await waitUntil(timeout: .seconds(10)) { (messages(model).last?.text.count ?? 0) > 50 * round })
            #expect(model.isGenerating)
            model.stop()
            #expect(await waitUntil { !model.isGenerating })
            #expect(model.errorMessage == nil, "round \(round): Stop showed an error: \(model.errorMessage ?? "")")
            #expect(messages(model).last?.text.hasSuffix("Stopped.") == true, "round \(round)")
            await send(model, "Next")
            #expect(messages(model).last?.text == "Fresh reply.", "round \(round)")
        }
    }

    /// Keeps the simulator's saved active provider as it was: switching
    /// chats or providers saves the choice to the app's real settings.
    private func preservingActiveProvider(_ body: () async throws -> Void) async rethrows {
        let key = "iosActiveProviderID"
        let saved = UserDefaults.standard.object(forKey: key)
        defer { UserDefaults.standard.set(saved, forKey: key) }
        try await body()
    }

    @Test func anEmptyDraftSendsNothing() async throws {
        let server = ProviderFixtureServer([])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        for draft in ["", "   ", "\n\t "] {
            model.draft = draft
            model.send()
            #expect(!model.isGenerating)
        }
        try await Task.sleep(for: .milliseconds(300))
        #expect(server.requests.isEmpty)
        #expect(messages(model).isEmpty)
    }

    @Test func anInvalidBaseURLFailsWithoutARequest() async throws {
        let model = makeModel(1)
        for url in ["", "ftp://127.0.0.1/v1", "not a url", "file:///etc/passwd"] {
            model.profiles[0].baseURL = url
            model.errorMessage = nil
            model.draft = "Hello"
            model.send()
            #expect(await waitUntil { !model.isGenerating })
            #expect(model.errorMessage == MobileChatError.invalidBaseURL.localizedDescription, "\(url): \(model.errorMessage ?? "none")")
        }
        #expect(messages(model).allSatisfy { $0.role == .user }, "no assistant reply is left behind")
    }

    @Test func rapidSendsQueueInOrderWithTheirOwnOptions() async throws {
        let server = ProviderFixtureServer([.stream(Self.text("one")), .stream(Self.text("two")), .stream(Self.text("three"))])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        model.draft = "First"; model.send()
        model.toolsEnabled = true
        model.draft = "Second"; model.send()
        model.toolsEnabled = false
        model.reasoning = .off
        model.draft = "Third"; model.send()
        #expect(model.queuedMessages.map(\.text) == ["Second", "Third"])
        #expect(model.queuedMessages.map(\.options.toolsEnabled) == [true, false])
        #expect(await waitUntil { !model.isGenerating && model.queuedMessages.isEmpty })
        #expect(await waitUntil { messages(model).count == 6 })
        #expect(messages(model).map(\.text) == ["First", "one", "Second", "two", "Third", "three"])
        let offered = server.requests.map { $0.json["tools"] != nil }
        #expect(offered == [false, true, false], "each queued message keeps the tool choice it was written with")
    }

    @Test func aReplyStaysInItsChatWhenAnotherChatIsOpened() async throws {
        try await preservingActiveProvider {
            let slow = (0..<40).map { Self.delta(["content": "w\($0) "]) } + [Self.delta([:], finish: "stop"), "data: [DONE]\n\n"]
            let server = ProviderFixtureServer([.stream(slow)])
            let port = try await server.start()
            defer { server.stop() }
            let model = makeModel(port)
            let first = try #require(model.currentConversationID)
            model.draft = "Long answer please"
            model.send()
            #expect(await waitUntil { (messages(model).last?.text.count ?? 0) > 3 })
            let second = model.newConversation()
            #expect(second != first)
            model.openConversation(second)
            #expect(await waitUntil { !model.isGenerating })
            let firstChat = try #require(model.conversations.first { $0.id == first })
            let secondChat = try #require(model.conversations.first { $0.id == second })
            #expect(firstChat.messages.last?.text.hasPrefix("w0 w1 ") == true)
            #expect(firstChat.messages.last?.text.hasSuffix("w39 ") == true)
            #expect(secondChat.messages.isEmpty, "nothing streamed into the chat that was opened")
        }
    }

    @Test func changingTheProviderMidReplyFinishesOnTheOriginalOne() async throws {
        try await preservingActiveProvider {
            let slow = (0..<30).map { Self.delta(["content": "x\($0) "]) } + [Self.delta([:], finish: "stop"), "data: [DONE]\n\n"]
            let first = ProviderFixtureServer([.stream(slow)])
            let second = ProviderFixtureServer([.stream(Self.text("From the new provider."))])
            let port1 = try await first.start(), port2 = try await second.start()
            defer { first.stop(); second.stop() }
            let model = makeModel(port1)
            var other = profile(port2)
            other.name = "Other"
            model.profiles.append(other)
            model.draft = "Question"
            model.send()
            #expect(await waitUntil { (messages(model).last?.text.count ?? 0) > 3 })
            model.selectProfile(other.id)
            #expect(await waitUntil { !model.isGenerating })
            #expect(messages(model).last?.text.hasSuffix("x29 ") == true, "the reply finished on the provider it started with")
            #expect(second.requests.isEmpty)
            await send(model, "Next")
            #expect(messages(model).last?.text == "From the new provider.")
            #expect(first.requests.count == 1 && second.requests.count == 1)
        }
    }

    // MARK: Tools only from structured calls

    @Test func toolCallsWrittenAsProseNeverRun() async throws {
        let prose = #"I'll call {"name":"web_fetch","arguments":{"url":"https://example.invalid"}} and <tool_call>{"name":"memory_remember","arguments":{"text":"x"}}</tool_call> now."#
        let server = ProviderFixtureServer([.stream(Self.text(prose))])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        model.toolsEnabled = true
        await send(model, "Fetch it")
        let reply = try #require(messages(model).last)
        #expect(reply.text == prose)
        #expect(reply.toolActivities.isEmpty)
        #expect(server.requests.count == 1, "no tool result was sent back")
        #expect(model.pendingToolApproval == nil)
    }

    @Test func aDeclinedToolRunsNothingAndTheModelIsTold() async throws {
        let key = MobileToolApprovalMode.storageKey
        let old = UserDefaults.standard.object(forKey: key)
        defer { UserDefaults.standard.set(old, forKey: key) }
        UserDefaults.standard.set(MobileToolApprovalMode.always.rawValue, forKey: key)
        let call = [Self.delta(["tool_calls": [["index": 0, "id": "fetch-1", "type": "function", "function": ["name": "web_fetch", "arguments": #"{"url":"https://example.invalid/page"}"#]]]]),
                    Self.delta([:], finish: "tool_calls"), "data: [DONE]\n\n"]
        let server = ProviderFixtureServer([.stream(call), .stream(Self.text("Understood, I won't fetch it."))])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        model.toolsEnabled = true
        model.draft = "Read that page"
        model.send()
        #expect(await waitUntil { model.pendingToolApproval != nil })
        #expect(server.requests.count == 1)
        model.resolveApproval(false)
        #expect(await waitUntil { !model.isGenerating })
        let reply = try #require(messages(model).last)
        #expect(reply.toolActivities.map(\.status) == [.rejected])
        let toolResult = (server.requests.last?.json["messages"] as? [[String: Any]] ?? []).last { $0["role"] as? String == "tool" }
        #expect(toolResult?["tool_call_id"] as? String == "fetch-1")
        #expect(toolResult?["content"] as? String == MobileAppModel.rejectedOutput)
        #expect(server.requests.count == 2)
    }

    @Test func aModelThatNeverStopsCallingToolsIsCutOffAndAnswersWithoutTools() async throws {
        let call = [Self.delta(["tool_calls": [["index": 0, "id": "t", "type": "function", "function": ["name": "local_context", "arguments": #"{"kind":"time"}"#]]]]),
                    Self.delta([:], finish: "tool_calls"), "data: [DONE]\n\n"]
        let server = ProviderFixtureServer(Array(repeating: .stream(call), count: 8) + [.stream(Self.text("Best effort answer."))])
        let port = try await server.start()
        defer { server.stop() }
        let model = makeModel(port)
        model.toolsEnabled = true
        await send(model, "Loop forever")
        #expect(server.requests.count == 9)
        #expect(server.requests.last?.json["tools"] == nil, "the final request offers no tools")
        #expect(messages(model).last?.text.contains("Best effort answer.") == true)
        #expect(messages(model).last?.toolActivities.count == 8)
    }
}
