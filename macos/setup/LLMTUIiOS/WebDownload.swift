import Foundation
import Network

// This file is the same in the macOS and iOS apps; change both.

/// One GET request of the web tools: only to public addresses, at most five
/// redirects, and never more than a given number of bytes kept or read.
nonisolated struct WebDownload: Sendable {
    enum Failure: LocalizedError {
        case notAllowed
        case tooManyRedirects

        var errorDescription: String? {
            switch self {
            case .notAllowed: "This address is not a public web page, so it was not opened."
            case .tooManyRedirects: "The page redirected too many times."
            }
        }
    }

    struct Response: Sendable {
        let body: Data
        let http: HTTPURLResponse
        /// The body was longer than the limit; `body` is its beginning.
        let isCut: Bool
    }

    /// Answers requests without a network in tests. The relay is not used then.
    var stub: URLProtocol.Type?
    var makeRelay: @Sendable () throws -> WebRelay = { try WebRelay() }

    static func isAllowed(_ url: URL) -> Bool {
        guard ["http", "https"].contains(url.scheme?.lowercased() ?? ""), let host = url.host(percentEncoded: false),
              url.user == nil, url.password == nil else { return false }
        return WebAddress.isAllowedHost(host)
    }

    func fetch(_ request: URLRequest, limit: Int) async throws -> Response {
        guard let url = request.url, Self.isAllowed(url) else { throw Failure.notAllowed }
        let configuration = URLSessionConfiguration.ephemeral
        configuration.timeoutIntervalForResource = 120
        var relay: WebRelay?
        if let stub {
            configuration.protocolClasses = [stub]
        } else {
            let started = try makeRelay()
            relay = started
            configuration.proxyConfigurations = [try await started.start()]
        }
        defer { relay?.stop() }
        let receiver = Receiver(limit: limit)
        let session = URLSession(configuration: configuration, delegate: receiver, delegateQueue: nil)
        defer { session.invalidateAndCancel() }
        do {
            return try await receiver.run(session.dataTask(with: request))
        } catch {
            if relay?.refusedAddress == true { throw Failure.notAllowed }
            throw error
        }
    }

    /// Collects the body as it arrives and stops the transfer at the limit.
    private final class Receiver: NSObject, URLSessionDataDelegate, @unchecked Sendable {
        private let limit: Int
        private let lock = NSLock()
        private var continuation: CheckedContinuation<Response, any Error>?
        private var body = Data()
        private var redirects = 0
        private var failure: Failure?

        init(limit: Int) { self.limit = limit }

        func run(_ task: URLSessionDataTask) async throws -> Response {
            try await withTaskCancellationHandler {
                try await withCheckedThrowingContinuation { continuation in
                    lock.withLock { self.continuation = continuation }
                    task.resume()
                }
            } onCancel: {
                task.cancel()
            }
        }

        private func finish(_ result: Result<Response, any Error>) {
            let waiting = lock.withLock {
                defer { continuation = nil }
                return continuation
            }
            waiting?.resume(with: result)
        }

        // The callbacks below arrive one at a time on the session's queue.

        func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                        newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
            redirects += 1
            // Checked before the request is made. The relay would refuse a
            // private address too, but the system does not use a proxy for
            // addresses of this device.
            if redirects > 5 { failure = .tooManyRedirects } else if !(request.url.map(WebDownload.isAllowed) ?? false) { failure = .notAllowed }
            if failure == nil { completionHandler(request) } else { completionHandler(nil); task.cancel() }
        }

        func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
            let room = limit - body.count
            body.append(data.prefix(room))
            guard data.count > room, let http = dataTask.response as? HTTPURLResponse else { return }
            dataTask.cancel()
            finish(.success(Response(body: body.droppingPartialCharacter(), http: http, isCut: true)))
        }

        func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: (any Error)?) {
            if let failure {
                finish(.failure(failure))
            } else if let error {
                finish(.failure(error))
            } else if let http = task.response as? HTTPURLResponse {
                finish(.success(Response(body: body, http: http, isCut: false)))
            } else {
                finish(.failure(URLError(.badServerResponse)))
            }
        }
    }
}

nonisolated extension Data {
    /// Drops a UTF-8 character whose last bytes a size limit cut off.
    func droppingPartialCharacter() -> Data {
        for (back, byte) in reversed().prefix(4).enumerated() {
            if byte & 0b1100_0000 == 0b1000_0000 { continue }
            let length = byte < 0x80 ? 1 : byte >= 0xF0 ? 4 : byte >= 0xE0 ? 3 : byte >= 0xC0 ? 2 : 1
            return back + 1 < length ? Data(dropLast(back + 1)) : self
        }
        return self
    }
}
