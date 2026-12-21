import Foundation
import Testing
@testable import LLMTUIiOS

/// Opt-in tests against a real OpenAI-compatible server (llama.cpp, LM
/// Studio, ...). They never run unless the endpoint is given, so CI and a
/// plain `xcodebuild test` skip them. The simulator test runner only sees
/// variables passed with the `TEST_RUNNER_` prefix:
///
///     TEST_RUNNER_LLMTUI_IOS_TEST_BASE_URL=http://192.168.1.10:8080/v1 \
///     TEST_RUNNER_LLMTUI_IOS_TEST_MODEL=<fast model id> \
///     TEST_RUNNER_LLMTUI_IOS_TEST_TOOL_MODEL=<tool/agent model id> \
///     xcodebuild ... -only-testing:LLMTUIiOSTests/LiveProviderTests test
///
/// Optional: `LLMTUI_IOS_TEST_API_KEY`, `LLMTUI_IOS_TEST_CONTEXT` (tokens)
/// and `LLMTUI_IOS_TEST_GRAPH=1` for the slow task graph run. Model output
/// is checked loosely; the app's own bookkeeping is checked exactly.
enum LiveConfig {
    static let environment = ProcessInfo.processInfo.environment
    static let baseURL = environment["LLMTUI_IOS_TEST_BASE_URL"].flatMap { $0.isEmpty ? nil : $0 }
    static var enabled: Bool { baseURL != nil && fastModel != nil }
    static var fastModel: String? { environment["LLMTUI_IOS_TEST_MODEL"].flatMap { $0.isEmpty ? nil : $0 } }
    static var toolModel: String? { environment["LLMTUI_IOS_TEST_TOOL_MODEL"].flatMap { $0.isEmpty ? nil : $0 } ?? fastModel }
    static var apiKey: String { environment["LLMTUI_IOS_TEST_API_KEY"] ?? "" }
    static var contextWindow: Int? { environment["LLMTUI_IOS_TEST_CONTEXT"].flatMap(Int.init) }
    static var graphEnabled: Bool { enabled && environment["LLMTUI_IOS_TEST_GRAPH"] == "1" }

    static func profile(_ model: String) -> MobileProviderProfile {
        MobileProviderProfile(name: "Live test", type: .openAICompatible, baseURL: baseURL ?? "", model: model, contextWindow: contextWindow)
    }
}

/// What went over the wire, for checking the app's own request accounting.
nonisolated final class LiveWireLog: @unchecked Sendable {
    struct Exchange {
        var path: String
        var request: Data
        var response = Data()
        var status = 0
        var json: [String: Any] { (try? JSONSerialization.jsonObject(with: request)) as? [String: Any] ?? [:] }
        /// The streamed reply's finish reason and reported completion tokens.
        var finish: (reason: String?, completion: Int?) {
            var reason: String?, completion: Int?
            for line in String(decoding: response, as: UTF8.self).components(separatedBy: "\n") where line.hasPrefix("data: ") {
                guard let object = try? JSONSerialization.jsonObject(with: Data(line.dropFirst(6).utf8)) as? [String: Any] else { continue }
                for choice in object["choices"] as? [[String: Any]] ?? [] { if let value = choice["finish_reason"] as? String { reason = value } }
                if let usage = object["usage"] as? [String: Any], let value = usage["completion_tokens"] as? Int { completion = value }
            }
            return (reason, completion)
        }
    }
    private let lock = NSLock()
    private var items: [Exchange] = []
    var exchanges: [Exchange] { lock.withLock { items } }
    func begin(_ path: String, _ body: Data) -> Int { lock.withLock { items.append(Exchange(path: path, request: body)); return items.count - 1 } }
    func status(_ index: Int, _ code: Int) { lock.withLock { items[index].status = code } }
    func append(_ index: Int, _ data: Data) { lock.withLock { items[index].response.append(data) } }
    func reset() { lock.withLock { items = [] } }
}

/// Forwards each request unchanged to the real server through its own
/// URLSession and records both directions. Streams pass through as they arrive.
nonisolated final class LiveRecordingProtocol: URLProtocol, URLSessionDataDelegate, @unchecked Sendable {
    static let log = LiveWireLog()
    private var inner: URLSession?
    private var index = 0

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }

    override func startLoading() {
        var forwarded = request
        var body = request.httpBody ?? Data()
        if body.isEmpty, let stream = request.httpBodyStream {
            stream.open(); defer { stream.close() }
            var buffer = [UInt8](repeating: 0, count: 16_384)
            while stream.hasBytesAvailable { let count = stream.read(&buffer, maxLength: buffer.count); if count <= 0 { break }; body.append(contentsOf: buffer.prefix(count)) }
        }
        forwarded.httpBodyStream = nil
        forwarded.httpBody = body.isEmpty ? nil : body
        index = Self.log.begin(request.url?.path ?? "", body)
        let session = URLSession(configuration: .ephemeral, delegate: self, delegateQueue: nil)
        inner = session
        session.dataTask(with: forwarded).resume()
    }

    override func stopLoading() { inner?.invalidateAndCancel(); inner = nil }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive response: URLResponse, completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        Self.log.status(index, (response as? HTTPURLResponse)?.statusCode ?? 0)
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        completionHandler(.allow)
    }

    func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        Self.log.append(index, data)
        client?.urlProtocol(self, didLoad: data)
    }

    func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        if let error { client?.urlProtocol(self, didFailWithError: error) } else { client?.urlProtocolDidFinishLoading(self) }
        session.finishTasksAndInvalidate()
    }
}

@MainActor @Suite(.serialized, .enabled(if: LiveConfig.enabled, "Set LLMTUI_IOS_TEST_BASE_URL and LLMTUI_IOS_TEST_MODEL (TEST_RUNNER_ prefix) to run against a real server"))
struct LiveProviderTests {
    private func makeModel(_ modelID: String, recorded: Bool = false) -> MobileAppModel {
        let base = FileManager.default.temporaryDirectory.appending(path: "LiveProvider-\(UUID().uuidString)")
        let configuration = URLSessionConfiguration.ephemeral
        if recorded { configuration.protocolClasses = [LiveRecordingProtocol.self] }
        let model = MobileAppModel(
            conversationStore: MobileConversationStore(directory: base.appending(path: "Conversations")),
            documentStore: DocumentStore(root: base.appending(path: "Attachments")),
            runtime: MobileChatRuntime(session: recorded ? URLSession(configuration: configuration) : .shared),
            graphStore: TaskGraphStore(directory: base.appending(path: "TaskGraphs"))
        )
        let provider = LiveConfig.profile(modelID)
        model.profiles = [provider]
        model.activeProfileID = provider.id
        model.toolsEnabled = false
        model.reasoning = .off
        model.setExecutionMode(.chat)
        _ = model.newConversation()
        return model
    }

    /// Waits without spinning, for runs that take minutes.
    private func waitLong(_ seconds: Int, _ condition: () -> Bool) async -> Bool {
        let deadline = ContinuousClock.now.advanced(by: .seconds(seconds))
        while !condition() {
            if ContinuousClock.now >= deadline { return false }
            try? await Task.sleep(for: .milliseconds(200))
        }
        return true
    }

    private func send(_ model: MobileAppModel, _ text: String, within seconds: Int = 180) async -> (reply: MobileChatMessage?, elapsed: Duration) {
        let started = ContinuousClock.now
        model.errorMessage = nil
        model.draft = text
        model.send()
        let finished = await waitLong(seconds) { !model.isGenerating }
        #expect(finished, "no reply within \(seconds) s")
        if !finished { model.stop() }
        let reply = model.conversations.first { $0.id == model.currentConversationID }?.messages.last
        return (reply?.role == .assistant ? reply : nil, ContinuousClock.now - started)
    }

    /// Kept with the test result (xcresulttool export attachments) and
    /// printed for a terminal run.
    private func report(_ line: String) {
        print("LIVE: " + line)
        Attachment.record("LIVE: " + line + "\n", named: "live-report.txt")
    }

    @Test func catalogListsTheConfiguredModels() async throws {
        let models = try await MobileChatRuntime().discoverModels(profile: LiveConfig.profile(""), apiKey: LiveConfig.apiKey)
        report("models: \(models)")
        #expect(models.contains(try #require(LiveConfig.fastModel)))
        #expect(models.contains(try #require(LiveConfig.toolModel)))
    }

    @Test(arguments: [LiveConfig.fastModel, LiveConfig.toolModel].compactMap { $0 }.uniqued())
    func aChatReplyStreamsAndIsSaved(_ modelID: String) async throws {
        let model = makeModel(modelID)
        let (reply, elapsed) = await send(model, "Reply with exactly the word PONG and nothing else.")
        let text = try #require(reply?.text, "no reply: \(model.errorMessage ?? "")")
        report("[\(modelID)] PONG reply in \(elapsed): \(text.debugDescription)")
        #expect(model.errorMessage == nil)
        #expect(text.uppercased().contains("PONG"))
        #expect(reply?.isStreaming == false)
        #expect(!(text.contains("<think>")), "reasoning tags never reach the answer")
    }

    @Test(arguments: [LiveConfig.fastModel, LiveConfig.toolModel].compactMap { $0 }.uniqued())
    func aSecondTurnSeesTheFirst(_ modelID: String) async throws {
        let model = makeModel(modelID)
        _ = await send(model, "My code word is ORCHID-7. Reply only with OK.")
        let (reply, elapsed) = await send(model, "What is my code word? Reply with the code word only.")
        report("[\(modelID)] multi-turn reply in \(elapsed): \((reply?.text ?? "").debugDescription)")
        #expect(reply?.text.uppercased().contains("ORCHID") == true)
        #expect(model.conversations.first { $0.id == model.currentConversationID }?.messages.count == 4)
    }

    @Test func stoppingALongReplyThenAskingAgainWorks() async throws {
        let model = makeModel(try #require(LiveConfig.fastModel))
        var outcomes: [String] = []
        for round in 1...6 {
            model.errorMessage = nil
            model.draft = "Count from 1 to 3000, one number per line, no other text."
            model.send()
            let streaming = await waitLong(60) {
                !model.isGenerating || (model.conversations.first { $0.id == model.currentConversationID }?.messages.last?.text.count ?? 0) > 20
            }
            #expect(streaming, "neither text nor an end arrived")
            let stillGenerating = model.isGenerating
            model.stop()
            #expect(await waitLong(10) { !model.isGenerating })
            let stopped = model.conversations.first { $0.id == model.currentConversationID }?.messages.last
            outcomes.append("\(round): generating=\(stillGenerating) error=\(model.errorMessage ?? "none") chars=\(stopped?.text.count ?? 0)")
            if stillGenerating {
                #expect(model.errorMessage == nil, "Stop raised an error: \(outcomes.last ?? "")")
                #expect(stopped?.text.hasSuffix("Stopped.") == true, "\(outcomes.last ?? ""), ends: \(String(stopped?.text.suffix(40) ?? "").debugDescription)")
            }
            #expect(stopped?.isStreaming == false)
        }
        report("stops: \(outcomes)")
        let (reply, _) = await send(model, "Reply with exactly the word PONG and nothing else.")
        #expect(reply?.text.uppercased().contains("PONG") == true)
    }

    @Test func anUnknownModelIsAProviderError() async throws {
        let model = makeModel("no-such-model-\(UUID().uuidString.prefix(6))")
        let (reply, _) = await send(model, "Hello")
        report("unknown model error: \(model.errorMessage ?? "none")")
        #expect(model.errorMessage?.hasPrefix("Provider error") == true)
        #expect(reply == nil, "the empty failed reply is removed")
        #expect(!model.isGenerating)
    }

    @Test func reasoningStaysOutOfTheAnswer() async throws {
        let model = makeModel(try #require(LiveConfig.toolModel))
        model.reasoning = .on
        let (reply, elapsed) = await send(model, "Is 91 a prime number? Answer yes or no, then one short sentence.")
        let text = try #require(reply?.text)
        report("reasoning: \(reply?.reasoning?.count ?? 0) chars, answer in \(elapsed): \(text.prefix(120).debugDescription)")
        #expect(!text.isEmpty)
        #expect(!text.contains("<think>") && !text.contains("</think>"))
        #expect(text.lowercased().contains("no"))
    }

    @Test(arguments: [LiveConfig.fastModel, LiveConfig.toolModel].compactMap { $0 }.uniqued())
    func aNativeToolCallRunsAndItsResultIsUsed(_ modelID: String) async throws {
        let model = makeModel(modelID, recorded: true)
        LiveRecordingProtocol.log.reset()
        model.toolsEnabled = true
        let (reply, elapsed) = await send(model, "Use the local_context tool to get the current time on this device, then tell me the current year.")
        let activities = reply?.toolActivities ?? []
        let chat = LiveRecordingProtocol.log.exchanges.filter { $0.path.hasSuffix("chat/completions") }
        report("[\(modelID)] tools \(activities.map { "\($0.name):\($0.status.rawValue)" }), requests \(chat.count), in \(elapsed): \((reply?.text.prefix(160) ?? "").debugDescription)")
        let used = activities.filter { $0.name == "local_context" && $0.status == .completed }
        #expect(!used.isEmpty, "the model did not call local_context")
        guard !used.isEmpty else { return }
        // Every executed call was answered with a tool message carrying its id.
        let sentResults = chat.flatMap { ($0.json["messages"] as? [[String: Any]] ?? []).filter { $0["role"] as? String == "tool" } }
        let callIDs = Set(chat.flatMap { ($0.json["messages"] as? [[String: Any]] ?? []).flatMap { ($0["tool_calls"] as? [[String: Any]] ?? []).compactMap { $0["id"] as? String } } })
        #expect(!sentResults.isEmpty)
        #expect(sentResults.allSatisfy { callIDs.contains($0["tool_call_id"] as? String ?? "") })
        #expect(chat.count == activities.count + 1 || chat.count >= 2)
        let year = Calendar.current.component(.year, from: Date())
        #expect(reply?.text.contains(String(year)) == true)
    }

    @Test func agentModeFinishesAVerifiedRun() async throws {
        let model = makeModel(try #require(LiveConfig.toolModel), recorded: true)
        LiveRecordingProtocol.log.reset()
        model.toolsEnabled = true
        model.setExecutionMode(.agent)
        let (reply, elapsed) = await send(model, "Find out the current date on this device with local_context and tell me which weekday it is, in one sentence.", within: 600)
        let run = try #require(reply?.agentRun, "no agent run: \(model.errorMessage ?? "")")
        let chat = LiveRecordingProtocol.log.exchanges.filter { $0.path.hasSuffix("chat/completions") }
        report("agent: phase \(run.phase), stop \(String(describing: run.stopReason)), passes \(run.pass), checks \(run.checks.map { "\($0.complete)" }), requests \(chat.count), tools \(reply?.toolActivities.count ?? 0), in \(elapsed)")
        report("agent answer: \((reply?.text.prefix(200) ?? "").debugDescription)")
        #expect(run.phase == .finished)
        #expect(run.stopReason == .verified, "stop reason \(String(describing: run.stopReason))")
        #expect(!(reply?.text.isEmpty ?? true))
        // Planner + per pass (rounds + verifier): never more than the policy allows.
        #expect(run.pass <= run.maxPasses)
    }

    @Test(.enabled(if: LiveConfig.graphEnabled, "Set LLMTUI_IOS_TEST_GRAPH=1 for the slow task graph run"))
    func aTaskGraphPlansWaitsForApprovalAndRuns() async throws {
        let model = makeModel(try #require(LiveConfig.toolModel), recorded: true)
        LiveRecordingProtocol.log.reset()
        model.graphDefaults = try #require(UserDefaults(suiteName: "LiveProvider.\(UUID().uuidString)"))
        var policy = TaskGraphPolicy()
        policy.enabled = true
        model.updateGraphPolicy(policy)
        model.toolsEnabled = true
        model.setExecutionMode(.graph)
        let started = ContinuousClock.now
        model.draft = "Three steps. 1) Get the current date on this device with the local_context tool. 2) Independently, from your own knowledge and without any web tools, list three strengths of Go for command-line tools. 3) Combine both results into a two-sentence note dated today."
        model.send()
        #expect(await waitLong(300) { !model.isGenerating })
        let review = try #require(model.graph.review, "no plan: \(model.errorMessage ?? "") \(model.conversations.first?.messages.last?.taskGraph?.outcome ?? "")")
        let planned = LiveRecordingProtocol.log.exchanges.filter { $0.path.hasSuffix("chat/completions") }.count
        report("plan \(review.graph.nodes.map { "\($0.id)<-\($0.dependsOn) tools:\($0.tools)" }) in \(ContinuousClock.now - started), planner requests \(planned)")
        #expect(planned >= 1 && planned <= 2, "one planner request, at most one repair")
        #expect(LiveRecordingProtocol.log.exchanges.filter { $0.path.hasSuffix("chat/completions") }.allSatisfy { ($0.json["tools"] as? [Any]) == nil }, "the planner is offered no tools")
        // Nothing runs while the plan waits for review.
        try await Task.sleep(for: .seconds(2))
        #expect(LiveRecordingProtocol.log.exchanges.filter { $0.path.hasSuffix("chat/completions") }.count == planned)

        model.approveGraph(digest: review.digest)
        #expect(await waitLong(1_800) { !model.isGenerating }, "the graph did not finish in 30 minutes")
        let record = try #require(model.conversations.first { $0.id == model.currentConversationID }?.messages.last?.taskGraph)
        let chat = LiveRecordingProtocol.log.exchanges.filter { $0.path.hasSuffix("chat/completions") }
        for (number, exchange) in chat.enumerated() {
            let finish = exchange.finish
            report(String(format: "request %2d: status %d, max_tokens %@, tools %@, finish %@, completion %@", number + 1, exchange.status,
                          String(describing: exchange.json["max_tokens"] ?? "-"), (exchange.json["tools"] as? [Any]).map { "\($0.count)" } ?? "0",
                          finish.reason ?? "-", finish.completion.map(String.init) ?? "-"))
        }
        for node in record.nodes {
            report("node \(node.id): \(node.state.rawValue) attempts \(node.attempts) — \(node.reason) — \(node.assessments.map { "\($0.criterion):\($0.status.rawValue)" })")
        }
        report("graph: \(record.phase.rawValue), complete \(record.complete), used \(record.used), estimated \(record.usageEstimated), in \(ContinuousClock.now - started) — \(record.outcome)")

        #expect([.finished, .failed].contains(record.phase))
        // The card's accounting matches what went over the wire.
        #expect(record.used.modelRequests == chat.count)
        let executed = (model.conversations.first { $0.id == model.currentConversationID }?.messages.last?.toolActivities ?? []).filter { $0.status == .completed }
        #expect(record.used.toolCalls >= executed.count)
        // Success is claimed only with every node verified.
        if record.complete { #expect(record.nodes.allSatisfy { $0.state == .succeeded || $0.optional }) }
        #expect(record.complete == record.nodes.allSatisfy { $0.state == .succeeded || $0.optional })
    }
}

private extension Array where Element: Hashable {
    func uniqued() -> [Element] { var seen = Set<Element>(); return filter { seen.insert($0).inserted } }
}
