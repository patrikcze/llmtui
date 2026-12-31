import Foundation
import Network
import Testing
@testable import LLMTUIiOS

/// What the web tools connect to and how much they read. The names here are
/// answered by a fake resolver, and every connection goes to a server inside
/// the test or to a counter. The names have no dot because App Transport
/// Security allows plain HTTP only for local names.
@Suite(.serialized)
struct WebDownloadTests {
    /// A loopback HTTP server that answers by path.
    private final class Server: @unchecked Sendable {
        let listener: NWListener
        private let queue = DispatchQueue(label: "test-server")
        private let lock = NSLock()
        private var seen: [String] = []
        private var raw: [Data] = []
        var requests: [String] { lock.withLock { seen } }
        var received: [Data] { lock.withLock { raw } }

        init(_ answers: [String: String]) async throws {
            let parameters = NWParameters.tcp
            parameters.requiredInterfaceType = .loopback
            listener = try NWListener(using: parameters)
            listener.newConnectionHandler = { [self, queue] connection in
                connection.start(queue: queue)
                connection.receive(minimumIncompleteLength: 1, maximumLength: 65_536) { [self] data, _, _, _ in
                    let path = String(decoding: data ?? Data(), as: UTF8.self).split(separator: " ").dropFirst().first.map(String.init) ?? ""
                    lock.withLock { seen.append(path); raw.append(data ?? Data()) }
                    let answer = answers[path] ?? "HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
                    connection.send(content: Data(answer.utf8), contentContext: .finalMessage, isComplete: true, completion: .contentProcessed { _ in })
                }
            }
            await withCheckedContinuation { continuation in
                listener.stateUpdateHandler = { if case .ready = $0 { continuation.resume() } }
                listener.start(queue: queue)
            }
        }
        deinit { listener.cancel() }
    }

    private final class Dials: @unchecked Sendable {
        private let lock = NSLock()
        private var list: [WebAddress] = []
        var all: [WebAddress] { lock.withLock { list } }
        func add(_ address: WebAddress) { lock.withLock { list.append(address) } }
    }

    private static let good = WebAddress([93, 184, 215, 14]), dead = WebAddress([93, 184, 215, 15])
    private static func page(_ body: String) -> String { "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: \(body.utf8.count)\r\nConnection: close\r\n\r\n\(body)" }
    private static func redirect(_ url: String) -> String { "HTTP/1.1 302 Found\r\nLocation: \(url)\r\nContent-Length: 0\r\nConnection: close\r\n\r\n" }

    /// Fetches `url` with `names` as the only DNS answers. Every dial is
    /// recorded; the good address leads to `server`, the dead one to a closed port.
    private func fetch(_ url: String, names: [String: [WebAddress]], server: Server, dials: Dials) async throws -> WebDownload.Response {
        let port = server.listener.port!
        let download = WebDownload(makeRelay: {
            try WebRelay(
                resolve: { host in names[host] ?? [] },
                dial: { address, _ in
                    dials.add(address)
                    return NWConnection(host: "127.0.0.1", port: address == Self.dead ? 1 : port, using: .tcp)
                }
            )
        })
        return try await download.fetch(URLRequest(url: URL(string: url)!), limit: 10_000)
    }

    @Test func publicNamesWorkAndTheNextAddressIsTried() async throws {
        let server = try await Server(["/": Self.page("hello")]), dials = Dials()
        let private4 = WebAddress([10, 0, 0, 1])
        let response = try await fetch("http://site/", names: ["site": [private4, Self.dead, Self.good]], server: server, dials: dials)
        #expect(String(decoding: response.body, as: UTF8.self) == "hello")
        // The private answer is never dialed.
        #expect(dials.all == [Self.dead, Self.good])
    }

    @Test func aNameThatLeadsToThisNetworkIsRefusedWithoutADial() async throws {
        let server = try await Server(["/": Self.page("hello")]), dials = Dials()
        let answers = [[127, 0, 0, 1], [192, 168, 1, 1], [169, 254, 169, 254], [100, 64, 0, 1]].map { WebAddress($0.map(UInt8.init)) }
            + [WebAddress(literal: "::1")!, WebAddress(literal: "::ffff:10.0.0.1")!, WebAddress(literal: "64:ff9b::a00:1")!]
        for answer in answers {
            await #expect(throws: WebDownload.Failure.self) {
                _ = try await fetch("http://site/", names: ["site": [answer]], server: server, dials: dials)
            }
        }
        for url in ["http://127.0.0.1/", "http://localhost/", "http://10.0.0.1/", "http://[::1]/", "http://2130706433/", "ftp://site/", "http://user@site/"] {
            await #expect(throws: WebDownload.Failure.self, "\(url)") {
                _ = try await fetch(url, names: ["site": [Self.good]], server: server, dials: dials)
            }
        }
        #expect(dials.all.isEmpty && server.requests.isEmpty)
    }

    @Test func redirectsAreCheckedBeforeTheyAreFollowed() async throws {
        let server = try await Server([
            "/ok": Self.redirect("http://other/end"), "/end": Self.page("moved"),
            "/device": Self.redirect("http://127.0.0.1:9/"), "/lan": Self.redirect("http://inside/"),
            "/file": Self.redirect("ftp://site/x"), "/loop": Self.redirect("http://site/loop")
        ])
        let names = ["site": [Self.good], "other": [Self.good], "inside": [WebAddress([192, 168, 0, 5])]]
        let dials = Dials()
        let moved = try await fetch("http://site/ok", names: names, server: server, dials: dials)
        #expect(String(decoding: moved.body, as: UTF8.self) == "moved")
        for path in ["device", "lan", "file", "loop"] {
            await #expect(throws: WebDownload.Failure.self, "\(path)") {
                _ = try await fetch("http://site/\(path)", names: names, server: server, dials: dials)
            }
        }
        #expect(Set(dials.all.map(\.bytes)) == [Self.good.bytes])
    }

    @MainActor
    @Test func hostNamesThatLookLikeAddressPrefixesArePublic() {
        for host in ["fcc.gov", "fda.gov", "fd.example", "fe80.example.com", "10.example.com", "127.example.org"] {
            #expect(SafeWebFetcher.isPublicHost(host), "\(host)")
        }
        for host in ["fc00::1", "[fd12::1]", "fe80::1", "febf::1", "::1", "::ffff:10.0.0.1", "64:ff9b::7f00:1", "2002:7f00:1::",
                     "2130706433", "0x7f.0.0.1", "127.1", "0177.0.0.1", "localhost.", "a.localhost", "100.64.0.1", "198.18.0.1", "255.255.255.255"] {
            #expect(!SafeWebFetcher.isPublicHost(host), "\(host)")
        }
        #expect(SafeWebFetcher.isPublicHost("2606:4700:4700::1111"))
        #expect(SafeWebFetcher.isPublicHost("64:ff9b::808:808"))
    }

    @Test func encryptionReachesTheServerThroughTheRelay() async throws {
        let server = try await Server([:])
        await #expect(throws: URLError.self) {
            _ = try await fetch("https://site/", names: ["site": [Self.good]], server: server, dials: Dials())
        }
        // The server saw a TLS handshake naming the host, so the session
        // checks the certificate itself, against that name.
        let hello = try #require(server.received.first)
        #expect(hello.first == 0x16)
        #expect(hello.range(of: Data("site".utf8)) != nil)
    }

    @Test func anUnknownNameIsANetworkProblem() async throws {
        let server = try await Server([:])
        await #expect(throws: URLError.self) {
            _ = try await fetch("http://missing/", names: [:], server: server, dials: Dials())
        }
    }

    @Test func aDownloadStopsAtItsLimit() async throws {
        for announced in [nil, "10", "999999999"] {
            EndlessPage.reset(contentLength: announced)
            let response = try await WebDownload(stub: EndlessPage.self).fetch(URLRequest(url: URL(string: "https://long.example.com/")!), limit: 100_001)
            #expect(response.isCut)
            // The limit falls inside a two-byte character.
            #expect(response.body.count == 100_000)
            #expect(String(data: response.body, encoding: .utf8) != nil)
            #expect(await stopped())
            #expect(EndlessPage.sent < 2_000_000)
        }
    }

    @Test func cancellingStopsTheTransfer() async throws {
        EndlessPage.reset(contentLength: nil)
        let task = Task { try await WebDownload(stub: EndlessPage.self).fetch(URLRequest(url: URL(string: "https://long.example.com/")!), limit: .max) }
        while EndlessPage.sent == 0 { try await Task.sleep(for: .milliseconds(1)) }
        task.cancel()
        await #expect(throws: (any Error).self) { _ = try await task.value }
        #expect(await stopped())
    }

    private func stopped() async -> Bool {
        for _ in 0..<500 {
            if EndlessPage.isStopped { return true }
            try? await Task.sleep(for: .milliseconds(10))
        }
        return false
    }

    /// `web_fetch` and `web_research` go through the same check and limit.
    @MainActor
    @Test func theWebToolsUseTheCheckedDownload() async throws {
        SafeWebFetcher.clearRecentDocuments()
        SafeWebFetcher.download = WebDownload(stub: EndlessPage.self)
        defer { SafeWebFetcher.download = WebDownload(); SafeWebFetcher.clearRecentDocuments() }
        EndlessPage.reset(contentLength: "10")
        await #expect { _ = try await SafeWebFetcher.fetch("https://long.example.com/") } throws: {
            if case MobileChatError.responseTooLarge = $0 { true } else { false }
        }
        #expect(await stopped())

        let server = try await Server(["/": Self.redirect("http://inside/")]), dials = Dials(), port = server.listener.port!
        SafeWebFetcher.download = WebDownload(makeRelay: {
            try WebRelay(
                resolve: { $0 == "site" ? [Self.good] : [WebAddress([192, 168, 0, 5])] },
                dial: { address, _ in dials.add(address); return NWConnection(host: "127.0.0.1", port: port, using: .tcp) }
            )
        })
        await #expect { _ = try await SafeWebFetcher.fetch("http://site/") } throws: {
            if case MobileChatError.unsafeURL = $0 { true } else { false }
        }
        #expect(dials.all == [Self.good])
    }
}

/// Sends the same two-byte character for as long as anyone listens.
private nonisolated final class EndlessPage: URLProtocol, @unchecked Sendable {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var count = 0
    nonisolated(unsafe) private static var stopped = false
    nonisolated(unsafe) private static var length: String?
    static var sent: Int { lock.withLock { count } }
    static var isStopped: Bool { lock.withLock { stopped } }
    static func reset(contentLength: String?) { lock.withLock { count = 0; stopped = false; length = contentLength } }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        let headers = ["Content-Type": "text/plain"].merging(Self.lock.withLock { Self.length }.map { ["Content-Length": $0] } ?? [:]) { $1 }
        client?.urlProtocol(self, didReceive: HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: "HTTP/1.1", headerFields: headers)!, cacheStoragePolicy: .notAllowed)
        sendMore()
    }
    private func sendMore() {
        guard !Self.isStopped else { return }
        client?.urlProtocol(self, didLoad: Data(String(repeating: "é", count: 8_192).utf8))
        Self.lock.withLock { Self.count += 16_384 }
        DispatchQueue.global().asyncAfter(deadline: .now() + .milliseconds(2)) { self.sendMore() }
    }
    override func stopLoading() { Self.lock.withLock { Self.stopped = true } }
}
