import Darwin
import Foundation

// This file is the same in the macOS and iOS apps; change both.

/// Decides which network addresses the web tools may contact. It follows
/// `internal/web/ssrf.go`: a page or a model must not reach this device, the
/// local network or an overlay network.
///
/// Endpoints the person configured (model providers, MCP servers) do not go
/// through this check.
nonisolated struct WebAddress: Equatable, Sendable {
    /// 4 bytes for IPv4, 16 for IPv6.
    let bytes: [UInt8]

    init(_ bytes: [UInt8]) {
        // ::ffff:a.b.c.d is another way to write an IPv4 address.
        let mapped = [UInt8](repeating: 0, count: 10) + [0xFF, 0xFF]
        self.bytes = bytes.count == 16 && Array(bytes.prefix(12)) == mapped ? Array(bytes.suffix(4)) : bytes
    }

    /// A numeric address in its standard form, with or without the brackets
    /// of a URL. A zone ("%en0") names an interface of this device, so it is
    /// not accepted.
    init?(literal host: String) {
        let text = host.hasPrefix("[") && host.hasSuffix("]") ? String(host.dropFirst().dropLast()) : host
        var v4 = in_addr(), v6 = in6_addr()
        if inet_pton(AF_INET, text, &v4) == 1 {
            // "0177.0.0.1" is read as decimal here and as octal elsewhere.
            guard !text.split(separator: ".").contains(where: { $0.count > 1 && $0.hasPrefix("0") }) else { return nil }
            self.init(withUnsafeBytes(of: &v4) { Array($0) })
        } else if inet_pton(AF_INET6, text, &v6) == 1 {
            self.init(withUnsafeBytes(of: &v6) { Array($0) })
        } else {
            return nil
        }
    }

    private static let blocked: [(bytes: [UInt8], bits: Int)] = [
        ([0], 8),                      // this network
        ([10], 8),                     // private
        ([100, 64], 10),               // carrier-grade NAT, overlay networks
        ([127], 8),                    // loopback
        ([169, 254], 16),              // link-local, cloud metadata
        ([172, 16], 12),               // private
        ([192, 0, 0], 24),             // protocol assignments
        ([192, 168], 16),              // private
        ([198, 18], 15),               // benchmarking
        ([224], 4),                    // multicast
        ([240], 4)                     // reserved, broadcast
    ]

    private static let blocked6: [(bytes: [UInt8], bits: Int)] = [
        ([0x00, 0x64, 0xFF, 0x9B, 0x00, 0x01], 48),    // local-use NAT64
        ([0x01, 0, 0, 0, 0, 0, 0, 0], 64),             // discard-only
        ([0x20, 0x01, 0, 0], 32),                      // Teredo: tunnels to IPv4
        ([0x20, 0x01, 0, 0x02, 0, 0], 48),             // benchmarking
        ([0x20, 0x02], 16),                            // 6to4: tunnels to IPv4
        ([0xFC], 7),                                   // unique local
        ([0xFE, 0x80], 10),                            // link-local
        ([0xFF], 8)                                    // multicast
    ]

    /// IPv6 ranges whose last four bytes are the IPv4 address the traffic
    /// really goes to: IPv4-compatible (with ::1 and ::), translated, NAT64.
    private static let embedding: [(bytes: [UInt8], bits: Int)] = [
        ([UInt8](repeating: 0, count: 12), 96),
        ([0, 0, 0, 0, 0, 0, 0, 0, 0xFF, 0xFF, 0, 0], 96),
        ([0x00, 0x64, 0xFF, 0x9B, 0, 0, 0, 0, 0, 0, 0, 0], 96)
    ]

    var isPublic: Bool {
        guard bytes.count == 16 else {
            return bytes.count == 4 && !Self.blocked.contains { matches($0.bytes, $0.bits) }
        }
        if Self.embedding.contains(where: { matches($0.bytes, $0.bits) }) {
            return WebAddress(Array(bytes.suffix(4))).isPublic
        }
        return !Self.blocked6.contains { matches($0.bytes, $0.bits) }
    }

    private func matches(_ prefix: [UInt8], _ bits: Int) -> Bool {
        for index in 0..<((bits + 7) / 8) {
            let mask = UInt8(truncatingIfNeeded: 0xFF00 >> min(8, bits - index * 8))
            guard index < prefix.count, bytes[index] & mask == prefix[index] & mask else { return false }
        }
        return true
    }

    /// Whether a URL's host may be tried at all. A name is only a first
    /// check: `WebRelay` judges the addresses it resolves to.
    static func isAllowedHost(_ host: String) -> Bool {
        var name = host.lowercased()
        if name.hasSuffix(".") { name.removeLast() }
        if let address = WebAddress(literal: name) { return address.isPublic }
        guard !name.isEmpty, name.allSatisfy({ !"[]:%/\\@".contains($0) && !$0.isWhitespace }) else { return false }
        if name == "localhost" || name.hasSuffix(".localhost") || name == "local" || name.hasSuffix(".local") { return false }
        // "127.1", "0x7f.0.0.1" and "2130706433" are addresses to some
        // parsers and names to others. No real domain ends in a number.
        let last = name.split(separator: ".", omittingEmptySubsequences: false).last ?? ""
        let isNumber = last.allSatisfy { $0.isASCII && $0.isNumber }
            || (last.hasPrefix("0x") && last.dropFirst(2).allSatisfy(\.isHexDigit))
        return !last.isEmpty && !isNumber
    }

    /// The addresses of a host name, or of a numeric host itself.
    static func resolve(_ host: String) async throws -> [WebAddress] {
        if let literal = WebAddress(literal: host) { return [literal] }
        return try await withCheckedThrowingContinuation { continuation in
            DispatchQueue.global(qos: .userInitiated).async {
                var hints = addrinfo()
                hints.ai_socktype = SOCK_STREAM
                hints.ai_flags = AI_ADDRCONFIG
                var list: UnsafeMutablePointer<addrinfo>?
                guard getaddrinfo(host, nil, &hints, &list) == 0 else {
                    continuation.resume(throwing: URLError(.cannotFindHost))
                    return
                }
                defer { freeaddrinfo(list) }
                var found: [WebAddress] = []
                var next = list
                while let entry = next?.pointee {
                    let family = entry.ai_family
                    if family == AF_INET {
                        entry.ai_addr.withMemoryRebound(to: sockaddr_in.self, capacity: 1) { pointer in
                            var address = pointer.pointee.sin_addr
                            found.append(WebAddress(withUnsafeBytes(of: &address) { Array($0) }))
                        }
                    } else if family == AF_INET6 {
                        entry.ai_addr.withMemoryRebound(to: sockaddr_in6.self, capacity: 1) { pointer in
                            var address = pointer.pointee.sin6_addr
                            found.append(WebAddress(withUnsafeBytes(of: &address) { Array($0) }))
                        }
                    }
                    next = entry.ai_next
                }
                continuation.resume(returning: found)
            }
        }
    }
}
