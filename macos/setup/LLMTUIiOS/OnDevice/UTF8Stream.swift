/// Turns a stream of byte pieces into text without ever splitting a
/// character: a token may end in the middle of one ("ř" or an emoji).
nonisolated struct UTF8Stream {
    private var pending: [UInt8] = []

    /// Adds bytes and returns the text that is complete so far.
    mutating func append(_ bytes: [UInt8]) -> String {
        pending += bytes
        let cut = Self.completePrefix(pending)
        guard cut > 0 else { return "" }
        let text = String(decoding: pending[..<cut], as: UTF8.self)
        pending.removeFirst(cut)
        return text
    }

    /// What is left at the end; a broken character becomes U+FFFD.
    mutating func finish() -> String {
        defer { pending = [] }
        return String(decoding: pending, as: UTF8.self)
    }

    /// The length up to a trailing, still incomplete sequence.
    private static func completePrefix(_ bytes: [UInt8]) -> Int {
        var start = bytes.count - 1
        var continuation = 0
        while start >= 0, continuation < 3, bytes[start] & 0xC0 == 0x80 {
            start -= 1
            continuation += 1
        }
        guard start >= 0 else { return bytes.count }
        let needed = switch bytes[start] {
        case 0xC2...0xDF: 1
        case 0xE0...0xEF: 2
        case 0xF0...0xF4: 3
        default: 0
        }
        return continuation < needed ? start : bytes.count
    }
}
