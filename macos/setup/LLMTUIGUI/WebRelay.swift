import Foundation
import Network

// This file is the same in the macOS and iOS apps; change both.

/// Makes every connection of one web request go to an address that was
/// checked.
///
/// `URLSession` resolves host names itself, so a check made beforehand could
/// see one answer and the connection use another. Here the session is told to
/// use a SOCKS proxy on this device instead: it hands the host name over, and
/// the relay resolves it, drops the addresses that are not public and connects
/// to one of the others by number. That also covers redirects. TLS runs
/// through the relay unchanged, so certificates are still verified against
/// the host name.
///
/// The relay lives as long as one request, listens on the loopback interface
/// only and asks for a password that is never written anywhere.
nonisolated final class WebRelay: @unchecked Sendable {
    typealias Resolver = @Sendable (String) async throws -> [WebAddress]
    typealias Dialer = @Sendable (WebAddress, UInt16) -> NWConnection

    /// Seconds for all the addresses of one host together.
    static let connectTimeout: TimeInterval = 12

    private let queue = DispatchQueue(label: "llmtui.web-relay")
    private let listener: NWListener
    private let resolve: Resolver
    private let dial: Dialer
    private let password = UUID().uuidString
    private var connections: [NWConnection] = []
    private var stopped = false
    private var refused = false

    init(resolve: @escaping Resolver = WebAddress.resolve, dial: @escaping Dialer = WebRelay.connection) throws {
        let parameters = NWParameters.tcp
        parameters.requiredInterfaceType = .loopback
        listener = try NWListener(using: parameters)
        self.resolve = resolve
        self.dial = dial
    }

    static func connection(to address: WebAddress, port: UInt16) -> NWConnection {
        let data = Data(address.bytes)
        let host: NWEndpoint.Host = data.count == 4 ? .ipv4(IPv4Address(data)!) : .ipv6(IPv6Address(data)!)
        return NWConnection(host: host, port: NWEndpoint.Port(rawValue: port)!, using: .tcp)
    }

    /// Whether a connection was refused because no address was public.
    var refusedAddress: Bool { queue.sync { refused } }

    /// Starts listening and returns the proxy setting for the session.
    func start() async throws -> ProxyConfiguration {
        listener.newConnectionHandler = { [weak self] in self?.accept($0) }
        let port = try await withCheckedThrowingContinuation { (continuation: CheckedContinuation<NWEndpoint.Port, any Error>) in
            let waiting = QueueOnly<CheckedContinuation<NWEndpoint.Port, any Error>?>(continuation)
            listener.stateUpdateHandler = { [listener] state in
                switch state {
                case .ready:
                    if let port = listener.port { waiting.value?.resume(returning: port) } else { waiting.value?.resume(throwing: URLError(.cannotConnectToHost)) }
                    waiting.value = nil
                case .failed(let error), .waiting(let error):
                    waiting.value?.resume(throwing: error)
                    waiting.value = nil
                case .cancelled:
                    waiting.value?.resume(throwing: CancellationError())
                    waiting.value = nil
                default: break
                }
            }
            listener.start(queue: queue)
        }
        let proxy = ProxyConfiguration(socksv5Proxy: .hostPort(host: "127.0.0.1", port: port))
        proxy.applyCredential(username: "llmtui", password: password)
        return proxy
    }

    func stop() {
        queue.async { [self] in
            stopped = true
            listener.cancel()
            connections.forEach { $0.cancel() }
            connections = []
        }
    }

    // MARK: - SOCKS5 (RFC 1928, RFC 1929). Everything below runs on `queue`.

    private func track(_ connection: NWConnection) -> Bool {
        guard !stopped else { connection.cancel(); return false }
        connections.append(connection)
        return true
    }

    private func close(_ connection: NWConnection) {
        connection.cancel()
        connections.removeAll { $0 === connection }
    }

    private func accept(_ client: NWConnection) {
        guard track(client) else { return }
        client.start(queue: queue)
        read(2, from: client) { [self] head in
            guard head[0] == 5 else { return close(client) }
            read(Int(head[1]), from: client) { [self] methods in
                guard methods.contains(2) else { return close(client) }
                send([5, 2], to: client)
                authenticate(client)
            }
        }
    }

    private func authenticate(_ client: NWConnection) {
        read(2, from: client) { [self] head in
            read(Int(head[1]) + 1, from: client) { [self] name in
                read(Int(name[name.count - 1]), from: client) { [self] secret in
                    let accepted = secret == Array(password.utf8)
                    send([1, accepted ? 0 : 1], to: client)
                    if accepted { readRequest(client) } else { close(client) }
                }
            }
        }
    }

    private func readRequest(_ client: NWConnection) {
        read(4, from: client) { [self] head in
            guard head[0] == 5, head[1] == 1 else { return reply(7, to: client) }
            switch head[3] {
            case 1, 4:
                read(head[3] == 1 ? 6 : 18, from: client) { [self] rest in
                    connect(client, host: nil, addresses: [WebAddress(Array(rest.dropLast(2)))], port: Self.port(rest))
                }
            case 3:
                read(1, from: client) { [self] length in
                    read(Int(length[0]) + 2, from: client) { [self] rest in
                        guard let host = String(bytes: rest.dropLast(2), encoding: .utf8) else { return reply(1, to: client) }
                        connect(client, host: host, addresses: [], port: Self.port(rest))
                    }
                }
            default: reply(8, to: client)
            }
        }
    }

    private static func port(_ bytes: [UInt8]) -> UInt16 {
        UInt16(bytes[bytes.count - 2]) << 8 | UInt16(bytes[bytes.count - 1])
    }

    private func connect(_ client: NWConnection, host: String?, addresses: [WebAddress], port: UInt16) {
        guard let host else { return vet(client, addresses: addresses, port: port) }
        guard WebAddress.isAllowedHost(host) else { return vet(client, addresses: [], port: port) }
        Task { [self] in
            let answers = try? await resolve(host)
            queue.async { [self] in
                guard !stopped else { return }
                // No answer is a network problem, not a refusal.
                guard let answers, !answers.isEmpty else { return reply(4, to: client) }
                vet(client, addresses: answers, port: port)
            }
        }
    }

    private func vet(_ client: NWConnection, addresses: [WebAddress], port: UInt16) {
        let allowed = addresses.filter(\.isPublic)
        guard !allowed.isEmpty, port != 0 else {
            refused = true
            return reply(2, to: client)
        }
        attempt(client, addresses: Array(allowed.prefix(6)), port: port, deadline: Date().addingTimeInterval(Self.connectTimeout))
    }

    /// Tries the addresses in turn. Each gets an equal part of the time that
    /// is left, so a silent one cannot use up the time of the next.
    private func attempt(_ client: NWConnection, addresses: [WebAddress], port: UInt16, deadline: Date) {
        let left = deadline.timeIntervalSinceNow
        guard let address = addresses.first, left > 0, !stopped else { return reply(4, to: client) }
        let server = dial(address, port)
        guard track(server) else { return }
        let decided = QueueOnly(false)
        let next = { @Sendable [self] in
            guard !decided.value else { return }
            decided.value = true
            close(server)
            attempt(client, addresses: Array(addresses.dropFirst()), port: port, deadline: deadline)
        }
        server.stateUpdateHandler = { [self] state in
            switch state {
            case .ready:
                guard !decided.value else { return }
                decided.value = true
                server.stateUpdateHandler = nil
                send([5, 0, 0, 1, 0, 0, 0, 0, 0, 0], to: client)
                forward(from: client, to: server)
                forward(from: server, to: client)
            case .failed, .waiting: next()
            default: break
            }
        }
        server.start(queue: queue)
        queue.asyncAfter(deadline: .now() + left / Double(addresses.count)) { next() }
    }

    private func reply(_ code: UInt8, to client: NWConnection) {
        client.send(content: Data([5, code, 0, 1, 0, 0, 0, 0, 0, 0]), completion: .contentProcessed { [self] _ in close(client) })
    }

    private func send(_ bytes: [UInt8], to connection: NWConnection) {
        connection.send(content: Data(bytes), completion: .contentProcessed { [self] error in
            if error != nil { close(connection) }
        })
    }

    private func read(_ count: Int, from connection: NWConnection, then: @escaping ([UInt8]) -> Void) {
        guard count > 0 else { return then([]) }
        connection.receive(minimumIncompleteLength: count, maximumLength: count) { [self] data, _, _, _ in
            guard let data, data.count == count else { return close(connection) }
            then(Array(data))
        }
    }

    /// Copies one direction, reading more only after the last part was taken,
    /// so a fast server cannot fill the memory.
    private func forward(from source: NWConnection, to target: NWConnection) {
        source.receive(minimumIncompleteLength: 1, maximumLength: 65_536) { [self] data, _, ended, error in
            if error != nil {
                close(source); close(target)
                return
            }
            target.send(content: data, contentContext: ended ? .finalMessage : .defaultMessage, isComplete: ended, completion: .contentProcessed { [self] failure in
                if failure != nil { close(source); close(target) } else if !ended { forward(from: source, to: target) }
            })
        }
    }
}

/// A variable that callbacks share. They all run on the relay's serial queue,
/// one at a time, which the compiler cannot see.
nonisolated private final class QueueOnly<Value>: @unchecked Sendable {
    var value: Value
    init(_ value: Value) { self.value = value }
}
