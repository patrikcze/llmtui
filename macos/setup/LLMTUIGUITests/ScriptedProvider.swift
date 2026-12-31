import Foundation
@testable import LLMTUIGUI

/// A model server that answers chat requests from a queue of event streams,
/// without any network. It serves one host, so suites that use it run
/// serialized and the rest of the tests are unaffected.
nonisolated final class ScriptedProvider: URLProtocol, @unchecked Sendable {
    static let host = "scripted-provider.invalid"
    private static let lock = NSLock()
    nonisolated(unsafe) private static var replies: [String] = []
    nonisolated(unsafe) private static var bodies: [[String: Any]] = []

    /// Runs `body` with `replies` queued and returns the requests received.
    @MainActor
    static func serving(_ replies: [String], _ body: () async throws -> Void) async rethrows -> [[String: Any]] {
        lock.withLock { self.replies = replies; bodies = [] }
        URLProtocol.registerClass(Self.self)
        defer { URLProtocol.unregisterClass(Self.self) }
        try await body()
        return lock.withLock { bodies }
    }

    static func answer(_ text: String, finish: String? = "stop") -> String {
        stream(["content": text], finish: finish)
    }

    static func calls(_ calls: [(name: String, arguments: String)], finish: String = "tool_calls") -> String {
        stream(["tool_calls": calls.enumerated().map { index, call in
            ["index": index, "id": "call-\(index)", "type": "function",
             "function": ["name": call.name, "arguments": call.arguments]] as [String: Any]
        }], finish: finish)
    }

    private static func stream(_ delta: [String: Any], finish: String?) -> String {
        var choice: [String: Any] = ["index": 0, "delta": delta]
        if let finish { choice["finish_reason"] = finish }
        let data = try! JSONSerialization.data(withJSONObject: ["choices": [choice]])
        return "data: \(String(decoding: data, as: UTF8.self))\n\n" + (finish == nil ? "" : "data: [DONE]\n\n")
    }

    /// The tool results the model was sent in `request`, by call id.
    static func toolResults(in request: [String: Any]) -> [String: String] {
        let messages = request["messages"] as? [[String: Any]] ?? []
        return messages.reduce(into: [:]) { results, message in
            guard message["role"] as? String == "tool", let id = message["tool_call_id"] as? String else { return }
            results[id] = message["content"] as? String
        }
    }

    override class func canInit(with request: URLRequest) -> Bool { request.url?.host == host }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        var data = request.httpBody ?? Data()
        if let stream = request.httpBodyStream {
            stream.open()
            var buffer = [UInt8](repeating: 0, count: 65_536)
            while case let count = stream.read(&buffer, maxLength: buffer.count), count > 0 { data.append(contentsOf: buffer.prefix(count)) }
            stream.close()
        }
        let body = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any] ?? [:]
        let reply = Self.lock.withLock {
            Self.bodies.append(body)
            return Self.replies.isEmpty ? Self.answer("(no reply scripted)") : Self.replies.removeFirst()
        }
        let response = HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: "HTTP/1.1", headerFields: ["Content-Type": "text/event-stream"])!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocol(self, didLoad: Data(reply.utf8))
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}
