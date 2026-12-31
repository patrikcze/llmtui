import Foundation

/// One remembered preference. Field names, and `tags` being omitted when
/// empty, mirror the Go `internal/memory.Snippet` struct exactly: this store
/// reads and writes the very same `memory.yaml` file the `llmtui` terminal
/// app uses, not a separate one, so a snippet saved from this chat and one
/// saved from `llmtui` end up in the same list either app can see.
struct MemorySnippet: Equatable, Sendable {
    let id: String
    var text: String
    let createdAt: Date
    var updatedAt: Date
    var tags: [String]
}

enum MemoryStoreError: LocalizedError {
    case emptyText
    case notFound(String)
    case looksLikeSecret
    case unreadable
    case busy

    var errorDescription: String? {
        switch self {
        case .emptyText: "Memory text is empty."
        case .notFound(let id): "No memory snippet with id \"\(id)\"."
        case .looksLikeSecret: "This looks like a secret (an API key, password, or token) and was not saved. Memory is for preferences, not credentials."
        case .unreadable: "The memory file has a part this app cannot read, so it was left unchanged."
        case .busy: "Another app is changing the memory file. Try again in a moment."
        }
    }
}

/// Reads and writes `~/.local/share/llmtui/memory.yaml`: the same path,
/// format, and behavior (100-snippet cap evicting the oldest, 4+ character
/// ID-prefix removal, keyword-overlap `relevant` scoring with the same
/// stopword list) as the Go `internal/memory` package, so this is a second
/// reader/writer of that one file rather than a competing store. See
/// `internal/memory/memory.go` for the authoritative behavior this mirrors.
actor MemoryStore {
    static let defaultPath = "~/.local/share/llmtui/memory.yaml"
    static let shared = MemoryStore()

    private let path: String
    private let maxSnippets: Int
    private let lockTimeout: TimeInterval

    init(path: String = MemoryStore.defaultPath, maxSnippets: Int = 100, lockTimeout: TimeInterval = 5) {
        self.lockTimeout = lockTimeout
        self.path = (path as NSString).expandingTildeInPath
        self.maxSnippets = max(maxSnippets, 1)
    }

    func load() throws -> [MemorySnippet] {
        guard FileManager.default.fileExists(atPath: path) else { return [] }
        let text = try String(contentsOfFile: path, encoding: .utf8)
        return try MemoryYAML.read(text)
    }

    @discardableResult
    func add(text: String, tags: [String] = []) throws -> MemorySnippet {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { throw MemoryStoreError.emptyText }
        guard !SecretHeuristics.looksLikeSecret(trimmed) else { throw MemoryStoreError.looksLikeSecret }

        let now = Date()
        let snippet = MemorySnippet(id: Self.newID(), text: trimmed, createdAt: now, updatedAt: now, tags: tags)
        try update { snippets in
            snippets.append(snippet)
            if snippets.count > maxSnippets {
                snippets.sort { $0.createdAt < $1.createdAt }
                snippets.removeFirst(snippets.count - maxSnippets)
            }
        }
        return snippet
    }

    /// Removes a snippet by exact ID, or by an unambiguous prefix of 4 or
    /// more characters — matching Go's `Store.Remove`.
    func remove(id: String) throws {
        try update { snippets in
            let before = snippets.count
            snippets.removeAll { $0.id == id || (id.count >= 4 && $0.id.hasPrefix(id)) }
            guard snippets.count < before else { throw MemoryStoreError.notFound(id) }
        }
    }

    /// Replaces the snippets with what `change` makes of them. Neither this
    /// app nor llmtui can change the file in between.
    private func update(_ change: (inout [MemorySnippet]) throws -> Void) throws {
        try FileManager.default.createDirectory(
            atPath: (path as NSString).deletingLastPathComponent,
            withIntermediateDirectories: true,
            attributes: [.posixPermissions: 0o700]
        )
        do {
            try FileLock.withLock(path, timeout: lockTimeout) {
                var snippets = try load()
                try change(&snippets)
                try save(snippets)
            }
        } catch is FileLock.Timeout {
            throw MemoryStoreError.busy
        }
    }

    /// Up to `limit` snippets whose words overlap `query`, best matches
    /// first — the same keyword scoring as Go's `memory.Relevant`.
    func relevant(to query: String, limit: Int) throws -> [MemorySnippet] {
        guard limit > 0 else { return [] }
        let snippets = try load()
        guard !snippets.isEmpty else { return [] }
        let queryWords = Self.keywordSet(query)
        let scored: [(MemorySnippet, Int)] = snippets.compactMap { snippet in
            let score = Self.keywordSet(snippet.text).intersection(queryWords).count
            return score > 0 ? (snippet, score) : nil
        }
        return scored
            .sorted { $0.1 > $1.1 }
            .prefix(limit)
            .map(\.0)
    }

    private func save(_ snippets: [MemorySnippet]) throws {
        let directory = (path as NSString).deletingLastPathComponent
        let text = MemoryYAML.render(snippets)
        let temporary = directory + "/." + UUID().uuidString + ".memory.yaml.tmp"
        try text.write(toFile: temporary, atomically: true, encoding: .utf8)
        try FileManager.default.setAttributes([.posixPermissions: 0o600], ofItemAtPath: temporary)
        if FileManager.default.fileExists(atPath: path) {
            _ = try FileManager.default.replaceItem(
                at: URL(fileURLWithPath: path),
                withItemAt: URL(fileURLWithPath: temporary),
                backupItemName: nil,
                resultingItemURL: nil
            )
        } else {
            try FileManager.default.moveItem(atPath: temporary, toPath: path)
        }
    }

    private static func newID() -> String {
        (0..<4).map { _ in String(format: "%02x", UInt8.random(in: 0...255)) }.joined()
    }

    private static let stopwords: Set<String> = [
        "the", "a", "an", "and", "or", "to", "of", "in", "for", "is", "are", "i",
        "me", "my", "you", "it", "with", "use", "using", "please", "prefer",
        "when", "how", "what", "can", "do", "does"
    ]

    /// Matches Go's `memory.keywordSet`: lowercase word runs of letters,
    /// marks and digits of any script, `.`, or `-`, at least 2 characters,
    /// minus stopwords. Scripts written without spaces also give every two
    /// neighbouring characters.
    private static func keywordSet(_ text: String) -> Set<String> {
        var words = Set<String>()
        var current = ""
        func flush() {
            let word = current.trimmingCharacters(in: CharacterSet(charactersIn: ".-"))
            current = ""
            if word.unicodeScalars.count >= 2, !stopwords.contains(word) { words.insert(word) }
            var previous: Unicode.Scalar?
            for scalar in word.unicodeScalars {
                guard isWrittenWithoutSpaces(scalar) else { previous = nil; continue }
                if let previous { words.insert(String(previous) + String(scalar)) }
                previous = scalar
            }
        }
        for scalar in text.lowercased().unicodeScalars {
            if isWordPart(scalar) || scalar == "." || scalar == "-" {
                current.unicodeScalars.append(scalar)
            } else {
                flush()
            }
        }
        flush()
        return words
    }

    private static func isWordPart(_ scalar: Unicode.Scalar) -> Bool {
        switch scalar.properties.generalCategory {
        case .uppercaseLetter, .lowercaseLetter, .titlecaseLetter, .modifierLetter, .otherLetter,
             .nonspacingMark, .spacingMark, .enclosingMark, .decimalNumber: true
        default: false
        }
    }

    /// Chinese, Japanese and Thai.
    private static func isWrittenWithoutSpaces(_ scalar: Unicode.Scalar) -> Bool {
        switch scalar.value {
        case 0x0E01...0x0E5B, 0x3005...0x3007, 0x3041...0x30FF, 0x31F0...0x31FF, 0x3400...0x4DBF,
             0x4E00...0x9FFF, 0xF900...0xFAFF, 0x20000...0x3FFFF: true
        default: false
        }
    }
}

/// A best-effort, content-based check for obvious credential material, so an
/// accidental "remember my API key sk-..." doesn't get written to a plain
/// local YAML file. Not a substitute for not pasting secrets into chat in
/// the first place — just a last line of defense for this one tool.
nonisolated enum SecretHeuristics {
    private static let knownPrefixes = [
        "sk-", "pk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_",
        "AKIA", "ASIA", "xox", "AIza", "glpat-", "npm_"
    ]

    static func looksLikeSecret(_ text: String) -> Bool {
        let compact = text.trimmingCharacters(in: .whitespacesAndNewlines)
        if knownPrefixes.contains(where: compact.contains) { return true }
        if compact.range(of: #"(?i)\b(api[_-]?key|secret|password|passwd|token|bearer)\b\s*[:=]\s*\S{6,}"#, options: .regularExpression) != nil {
            return true
        }
        // A single long run of base64/hex-alphabet characters with no
        // whitespace reads as a pasted key/token rather than a preference.
        if compact.range(of: #"^[A-Za-z0-9+/_=\-\.]{24,}$"#, options: .regularExpression) != nil {
            return true
        }
        return false
    }
}

/// A minimal reader/writer for the one shape of YAML this file ever holds: a
/// top-level block list of flat maps with a handful of known string/string-
/// array fields. Not a general YAML library — just enough to read back
/// whatever Go's yaml.v3 (or this file's own `render`) wrote for a
/// `[]memory.Snippet`, including quoted and block-scalar text values.
nonisolated enum MemoryYAML {
    static func render(_ snippets: [MemorySnippet]) -> String {
        guard !snippets.isEmpty else { return "[]\n" }
        var lines: [String] = []
        for snippet in snippets {
            lines.append("- id: \(snippet.id)")
            lines.append("  text: \(quoted(snippet.text))")
            lines.append("  created_at: \(iso(snippet.createdAt))")
            lines.append("  updated_at: \(iso(snippet.updatedAt))")
            if !snippet.tags.isEmpty {
                lines.append("  tags:")
                for tag in snippet.tags {
                    lines.append("    - \(quoted(tag))")
                }
            }
        }
        return lines.joined(separator: "\n") + "\n"
    }

    /// Like `parse`, but fails when any part of the file would be lost by
    /// writing back what was understood.
    static func read(_ text: String) throws -> [MemorySnippet] {
        var skipped = false
        let snippets = parse(text, skipped: &skipped)
        let isEmpty = text.split(separator: "\n").allSatisfy {
            let line = $0.trimmingCharacters(in: .whitespaces)
            return line.isEmpty || line.hasPrefix("#") || ["[]", "---", "null"].contains(line)
        }
        guard !skipped, isEmpty == snippets.isEmpty else { throw MemoryStoreError.unreadable }
        return snippets
    }

    static func parse(_ text: String) -> [MemorySnippet] {
        var skipped = false
        return parse(text, skipped: &skipped)
    }

    private static func parse(_ text: String, skipped: inout Bool) -> [MemorySnippet] {
        var records: [[String: Any]] = []
        var current: [String: Any] = [:]
        var recordIndent: Int?
        var listKey: String?
        var listIndent: Int?
        var blockKey: String?
        var blockEnd: Character?
        var blockIndent: Int?
        var blockLines: [String] = []

        func finishBlock() {
            guard let key = blockKey else { return }
            // "-" drops the line breaks at the end, "+" keeps them all, and
            // neither keeps one.
            if blockEnd != "+" { while blockLines.last == "" { blockLines.removeLast() } }
            var value = blockLines.joined(separator: "\n")
            if blockEnd != "-", !value.isEmpty { value += "\n" }
            current[key] = value
            blockKey = nil
            blockIndent = nil
            blockLines = []
        }

        func finishRecord() {
            finishBlock()
            if !current.isEmpty { records.append(current) }
            current = [:]
            listKey = nil
            listIndent = nil
        }

        /// Handles one "key: value" fragment (value may be empty, a
        /// block-scalar marker, or a real scalar) whose key starts at column
        /// `keyIndent` — the column nested tag-list items and block-scalar
        /// content lines are compared against to know they belong to it.
        func handleField(_ fieldText: String, keyIndent: Int) {
            guard let colon = fieldText.firstIndex(of: ":") else { return }
            let key = String(fieldText[fieldText.startIndex..<colon]).trimmingCharacters(in: .whitespaces)
            let rawValue = String(fieldText[fieldText.index(after: colon)...]).trimmingCharacters(in: .whitespaces)
            listKey = nil
            listIndent = nil
            if rawValue.isEmpty {
                listKey = key
                listIndent = keyIndent
                current[key] = [String]()
            } else if rawValue.range(of: "^[|>][1-9]?[+-]?$", options: .regularExpression) != nil {
                blockKey = key
                blockEnd = rawValue.dropFirst().last { "+-".contains($0) }
                // Given when the text itself starts with spaces.
                blockIndent = rawValue.compactMap(\.wholeNumberValue).first.map { keyIndent + $0 }
                blockLines = []
            } else {
                current[key] = scalarValue(rawValue)
            }
        }

        for rawLine in text.components(separatedBy: "\n") {
            let indent = rawLine.prefix { $0 == " " }.count
            let trimmed = rawLine.trimmingCharacters(in: .whitespaces)

            if blockKey != nil {
                if trimmed.isEmpty {
                    blockLines.append("")
                    continue
                }
                if let bi = blockIndent, indent >= bi {
                    blockLines.append(String(rawLine.dropFirst(bi)))
                    continue
                }
                if blockIndent == nil, indent > (recordIndent ?? -1) {
                    blockIndent = indent
                    blockLines.append(String(rawLine.dropFirst(indent)))
                    continue
                }
                finishBlock()
            }

            if trimmed.isEmpty { continue }

            let isDash = trimmed.hasPrefix("- ") || trimmed == "-"
            if isDash, let activeKey = listKey, let li = listIndent, indent > li {
                let itemText = trimmed == "-" ? "" : String(trimmed.dropFirst(2))
                var array = (current[activeKey] as? [String]) ?? []
                array.append(scalarValue(itemText))
                current[activeKey] = array
                continue
            }

            if isDash {
                if recordIndent == nil { recordIndent = indent }
                guard indent == recordIndent else { continue }
                finishRecord()
                let rest = trimmed == "-" ? "" : String(trimmed.dropFirst(2))
                if !rest.isEmpty { handleField(rest, keyIndent: indent + 2) }
                continue
            }

            handleField(trimmed, keyIndent: indent)
        }
        finishRecord()

        return records.compactMap { record in
            guard let id = record["id"] as? String, let text = record["text"] as? String,
                  record["tags"] == nil || record["tags"] is [String] else {
                skipped = true
                return nil
            }
            let created = (record["created_at"] as? String).flatMap(parseDate) ?? Date()
            let updated = (record["updated_at"] as? String).flatMap(parseDate) ?? created
            let tags = (record["tags"] as? [String]) ?? []
            return MemorySnippet(id: id, text: text, createdAt: created, updatedAt: updated, tags: tags)
        }
    }

    private static func iso(_ date: Date) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return formatter.string(from: date)
    }

    private static func parseDate(_ value: String) -> Date? {
        let withFraction = ISO8601DateFormatter()
        withFraction.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        if let date = withFraction.date(from: value) { return date }
        let plain = ISO8601DateFormatter()
        plain.formatOptions = [.withInternetDateTime]
        return plain.date(from: value)
    }

    /// Decodes one YAML scalar: double-quoted (JSON-style escapes),
    /// single-quoted (`''` is an escaped quote), or a bare plain scalar.
    private static func scalarValue(_ raw: String) -> String {
        let scalars = raw.unicodeScalars
        guard let first = scalars.first, scalars.count >= 2, scalars.last == first else { return raw }
        let inner = String(scalars.dropFirst().dropLast())
        if first == "\"" { return unescapeDoubleQuoted(inner) }
        if first == "'" { return inner.replacingOccurrences(of: "''", with: "'") }
        return raw
    }

    /// Double-quotes `value` with JSON-style escaping. This is valid YAML
    /// for any content (colons, newlines, control characters, …) and round-trips
    /// through this file's own parser and through Go's yaml.v3 reader —
    /// it just isn't byte-identical to what yaml.v3 itself would emit for a
    /// plain scalar that needed no escaping.
    private static func quoted(_ value: String) -> String {
        var result = "\""
        for scalar in value.unicodeScalars {
            switch scalar {
            case "\"": result += "\\\""
            case "\\": result += "\\\\"
            case "\n": result += "\\n"
            case "\t": result += "\\t"
            default:
                // YAML does not allow these as they are, so a file with one
                // could not be read again.
                switch scalar.properties.generalCategory {
                case .control, .lineSeparator, .paragraphSeparator: result += String(format: "\\u%04X", scalar.value)
                default: result.unicodeScalars.append(scalar)
                }
            }
        }
        result += "\""
        return result
    }

    /// Decodes the escapes of a double-quoted YAML scalar. One that is not
    /// valid stays as it was written.
    private static func unescapeDoubleQuoted(_ value: String) -> String {
        let simple: [Unicode.Scalar: Unicode.Scalar] = [
            "0": "\0", "a": "\u{07}", "b": "\u{08}", "t": "\t", "n": "\n", "v": "\u{0B}", "f": "\u{0C}", "r": "\r", "e": "\u{1B}",
            " ": " ", "\"": "\"", "/": "/", "\\": "\\", "N": "\u{85}", "_": "\u{A0}", "L": "\u{2028}", "P": "\u{2029}"
        ]
        let digits: [Unicode.Scalar: Int] = ["x": 2, "u": 4, "U": 8]
        var result = String.UnicodeScalarView()
        // By scalar: a joiner after an escape would otherwise count as part of
        // its last digit.
        var rest = Substring(value).unicodeScalars
        func number(_ text: Substring.UnicodeScalarView, _ kind: Unicode.Scalar) -> UInt32? {
            guard let count = digits[kind] else { return nil }
            let hex = text.prefix(count)
            return hex.count == count && hex.allSatisfy(\.properties.isASCIIHexDigit) ? UInt32(String(hex), radix: 16) : nil
        }
        while let char = rest.popFirst() {
            guard char == "\\", let kind = rest.first else { result.append(char); continue }
            if let scalar = simple[kind] {
                rest.removeFirst()
                result.append(scalar)
            } else if let code = number(rest.dropFirst(), kind) {
                let after = rest.dropFirst(1 + digits[kind]!)
                if let scalar = Unicode.Scalar(code) {
                    result.append(scalar)
                    rest = after
                } else if (0xD800..<0xDC00).contains(code), after.starts(with: "\\u".unicodeScalars), let low = number(after.dropFirst(2), "u"),
                          (0xDC00..<0xE000).contains(low), let scalar = Unicode.Scalar(0x10000 + (code - 0xD800) << 10 + (low - 0xDC00)) {
                    // Two halves of one character, as JSON writes it.
                    result.append(scalar)
                    rest = after.dropFirst(6)
                } else {
                    result.append("\\")
                }
            } else {
                result.append("\\")
            }
        }
        return String(result)
    }
}
