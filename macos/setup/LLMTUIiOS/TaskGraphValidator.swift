import CryptoKit
import Foundation

/// Why a plan was refused. Every validation failure is one of these, so a
/// plan is either fully valid or not used at all.
nonisolated struct TaskGraphError: LocalizedError, Equatable, Sendable {
    let message: String
    init(_ message: String) { self.message = message }
    var errorDescription: String? { "Invalid task graph: \(message)" }
}

// MARK: - Strict JSON

/// A parsed JSON value. Produced only by `StrictJSON`, which rejects what
/// `JSONSerialization` and `Codable` quietly accept: duplicate keys, data
/// after the value and nesting deeper than the plan schema needs.
nonisolated indirect enum StrictJSONValue: Equatable, Sendable {
    case object([(String, StrictJSONValue)])
    case array([StrictJSONValue])
    case string(String)
    case integer(Int)
    case fraction(Double)
    case bool(Bool)
    case null

    static func == (lhs: StrictJSONValue, rhs: StrictJSONValue) -> Bool {
        switch (lhs, rhs) {
        case let (.object(a), .object(b)): a.count == b.count && zip(a, b).allSatisfy { $0.0 == $1.0 && $0.1 == $1.1 }
        case let (.array(a), .array(b)): a == b
        case let (.string(a), .string(b)): a == b
        case let (.integer(a), .integer(b)): a == b
        case let (.fraction(a), .fraction(b)): a == b
        case let (.bool(a), .bool(b)): a == b
        case (.null, .null): true
        default: false
        }
    }
}

/// A small, strict JSON parser over UTF-8 bytes. Size and depth are checked
/// before and while parsing, so a hostile reply cannot make it work hard.
nonisolated struct StrictJSON {
    private let bytes: [UInt8]
    private var index = 0
    private let maxDepth: Int

    static func parse(_ text: String, maxBytes: Int, maxDepth: Int) throws -> StrictJSONValue {
        let data = Array(text.utf8)
        guard data.count <= maxBytes else {
            throw TaskGraphError("the plan is \(data.count) bytes, over the \(maxBytes) byte limit")
        }
        var parser = StrictJSON(bytes: data, maxDepth: maxDepth)
        parser.skipWhitespace()
        let value = try parser.value(depth: 1)
        parser.skipWhitespace()
        guard parser.index == data.count else { throw TaskGraphError("unexpected data after the plan") }
        return value
    }

    private init(bytes: [UInt8], maxDepth: Int) {
        self.bytes = bytes
        self.maxDepth = maxDepth
    }

    private var current: UInt8? { index < bytes.count ? bytes[index] : nil }

    private mutating func skipWhitespace() {
        while let byte = current, byte == 0x20 || byte == 0x0A || byte == 0x0D || byte == 0x09 { index += 1 }
    }

    private mutating func expect(_ literal: String) throws {
        for byte in literal.utf8 {
            guard current == byte else { throw TaskGraphError("malformed JSON") }
            index += 1
        }
    }

    private mutating func value(depth: Int) throws -> StrictJSONValue {
        guard depth <= maxDepth else { throw TaskGraphError("JSON nested deeper than \(maxDepth) levels") }
        switch current {
        case UInt8(ascii: "{"): return try object(depth: depth)
        case UInt8(ascii: "["): return try array(depth: depth)
        case UInt8(ascii: "\""): return .string(try string())
        case UInt8(ascii: "t"): try expect("true"); return .bool(true)
        case UInt8(ascii: "f"): try expect("false"); return .bool(false)
        case UInt8(ascii: "n"): try expect("null"); return .null
        case let byte? where byte == UInt8(ascii: "-") || (0x30...0x39).contains(byte): return try number()
        default: throw TaskGraphError("malformed JSON")
        }
    }

    private mutating func object(depth: Int) throws -> StrictJSONValue {
        index += 1
        var members: [(String, StrictJSONValue)] = []
        var keys = Set<String>()
        skipWhitespace()
        if current == UInt8(ascii: "}") { index += 1; return .object(members) }
        while true {
            skipWhitespace()
            guard current == UInt8(ascii: "\"") else { throw TaskGraphError("malformed JSON object") }
            let key = try string()
            guard keys.insert(key).inserted else { throw TaskGraphError("duplicate JSON key \"\(TaskGraphText.clip(key, bytes: 40))\"") }
            skipWhitespace()
            try expect(":")
            skipWhitespace()
            members.append((key, try value(depth: depth + 1)))
            skipWhitespace()
            if current == UInt8(ascii: ",") { index += 1; continue }
            try expect("}")
            return .object(members)
        }
    }

    private mutating func array(depth: Int) throws -> StrictJSONValue {
        index += 1
        var items: [StrictJSONValue] = []
        skipWhitespace()
        if current == UInt8(ascii: "]") { index += 1; return .array(items) }
        while true {
            skipWhitespace()
            items.append(try value(depth: depth + 1))
            skipWhitespace()
            if current == UInt8(ascii: ",") { index += 1; continue }
            try expect("]")
            return .array(items)
        }
    }

    private mutating func string() throws -> String {
        index += 1
        var scalars = String.UnicodeScalarView()
        var raw: [UInt8] = []
        func flush() throws {
            guard !raw.isEmpty else { return }
            guard let text = String(bytes: raw, encoding: .utf8) else { throw TaskGraphError("invalid UTF-8 in JSON") }
            scalars.append(contentsOf: text.unicodeScalars)
            raw.removeAll()
        }
        while let byte = current {
            index += 1
            switch byte {
            case UInt8(ascii: "\""):
                try flush()
                return String(scalars)
            case UInt8(ascii: "\\"):
                try flush()
                guard let escape = current else { throw TaskGraphError("malformed JSON string") }
                index += 1
                switch escape {
                case UInt8(ascii: "\""): scalars.append("\"")
                case UInt8(ascii: "\\"): scalars.append("\\")
                case UInt8(ascii: "/"): scalars.append("/")
                case UInt8(ascii: "b"): scalars.append("\u{08}")
                case UInt8(ascii: "f"): scalars.append("\u{0C}")
                case UInt8(ascii: "n"): scalars.append("\n")
                case UInt8(ascii: "r"): scalars.append("\r")
                case UInt8(ascii: "t"): scalars.append("\t")
                case UInt8(ascii: "u"):
                    var code = try hex4()
                    if (0xD800...0xDBFF).contains(code) {
                        try expect("\\u")
                        let low = try hex4()
                        guard (0xDC00...0xDFFF).contains(low) else { throw TaskGraphError("invalid JSON surrogate pair") }
                        code = 0x10000 + ((code - 0xD800) << 10) + (low - 0xDC00)
                    }
                    guard let scalar = Unicode.Scalar(code) else { throw TaskGraphError("invalid JSON escape") }
                    scalars.append(scalar)
                default:
                    throw TaskGraphError("invalid JSON escape")
                }
            case 0x00..<0x20:
                throw TaskGraphError("control character in JSON string")
            default:
                raw.append(byte)
            }
        }
        throw TaskGraphError("unterminated JSON string")
    }

    private mutating func hex4() throws -> UInt32 {
        var value: UInt32 = 0
        for _ in 0..<4 {
            guard let byte = current, let digit = Self.hexDigit(byte) else { throw TaskGraphError("invalid JSON escape") }
            value = value * 16 + digit
            index += 1
        }
        return value
    }

    private static func hexDigit(_ byte: UInt8) -> UInt32? {
        switch byte {
        case 0x30...0x39: UInt32(byte - 0x30)
        case 0x41...0x46: UInt32(byte - 0x41 + 10)
        case 0x61...0x66: UInt32(byte - 0x61 + 10)
        default: nil
        }
    }

    private mutating func number() throws -> StrictJSONValue {
        let start = index
        if current == UInt8(ascii: "-") { index += 1 }
        guard let first = current, (0x30...0x39).contains(first) else { throw TaskGraphError("malformed JSON number") }
        if first == 0x30 {
            index += 1
        } else {
            while let byte = current, (0x30...0x39).contains(byte) { index += 1 }
        }
        var isFraction = false
        if current == UInt8(ascii: ".") {
            isFraction = true
            index += 1
            guard let byte = current, (0x30...0x39).contains(byte) else { throw TaskGraphError("malformed JSON number") }
            while let byte = current, (0x30...0x39).contains(byte) { index += 1 }
        }
        if current == UInt8(ascii: "e") || current == UInt8(ascii: "E") {
            isFraction = true
            index += 1
            if current == UInt8(ascii: "+") || current == UInt8(ascii: "-") { index += 1 }
            guard let byte = current, (0x30...0x39).contains(byte) else { throw TaskGraphError("malformed JSON number") }
            while let byte = current, (0x30...0x39).contains(byte) { index += 1 }
        }
        let text = String(decoding: bytes[start..<index], as: UTF8.self)
        if !isFraction, let value = Int(text) { return .integer(value) }
        guard let value = Double(text), value.isFinite else { throw TaskGraphError("malformed JSON number") }
        return .fraction(value)
    }
}

// MARK: - Schema mapping

/// Reads a plan from JSON with an exact key set at every level.
nonisolated enum TaskGraphDecoder {
    private static let specKeys: Set<String> = ["version", "id", "goal", "nodes"]
    private static let nodeKeys: Set<String> = [
        "id", "objective", "depends_on", "optional", "effect", "tools", "inputs", "outputs", "criteria",
        "conditional_criteria", "required_reads", "max_attempts", "limits", "timeout"
    ]
    private static let outputKeys: Set<String> = ["name", "type"]
    private static let limitKeys: Set<String> = ["model_requests", "tokens", "tool_calls"]

    /// The model's plan text with only a leading code fence removed, like
    /// the reference planner; prose around the object is not tolerated.
    static func planText(_ reply: String) -> String {
        var trimmed = reply.trimmingCharacters(in: .whitespacesAndNewlines)
        if trimmed.hasPrefix("```"), let newline = trimmed.firstIndex(of: "\n") {
            trimmed = String(trimmed[trimmed.index(after: newline)...])
            if let end = trimmed.range(of: "```", options: .backwards) {
                trimmed = String(trimmed[..<end.lowerBound])
            }
        }
        return trimmed.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    static func decode(_ text: String, limits: TaskGraphLimits) throws -> TaskGraphSpec {
        let value = try StrictJSON.parse(text, maxBytes: limits.bytes, maxDepth: limits.jsonDepth)
        let object = try members(value, keys: specKeys, what: "plan")
        guard let nodesValue = object["nodes"], case .array(let items) = nodesValue else {
            throw TaskGraphError("the plan needs a \"nodes\" array")
        }
        guard items.count <= limits.nodes else { throw TaskGraphError("\(items.count) nodes, want 1 to \(limits.nodes)") }
        return TaskGraphSpec(
            version: try integer(object["version"], "version") ?? -1,
            id: try string(object["id"], "id") ?? "",
            goal: try string(object["goal"], "goal") ?? "",
            nodes: try items.map(node)
        )
    }

    private static func node(_ value: StrictJSONValue) throws -> TaskGraphNode {
        let object = try members(value, keys: nodeKeys, what: "node")
        let id = try string(object["id"], "node id") ?? ""
        let reads = try strings(object["required_reads"], "required_reads")
        guard reads.isEmpty else {
            throw TaskGraphError("node \"\(id)\" lists required_reads; workspace files cannot be read on iPhone or iPad, and attachment coverage cannot be proven, so required reads are not supported")
        }
        let effectText = try string(object["effect"], "effect") ?? ""
        guard let effect = TaskGraphEffect(rawValue: effectText) else {
            throw TaskGraphError("node \"\(id)\": effect must be read, write or external")
        }
        var timeout: Int?
        if let text = try string(object["timeout"], "timeout"), !text.isEmpty {
            guard let seconds = TaskGraphDuration.seconds(text) else { throw TaskGraphError("node \"\(id)\": timeout \"\(TaskGraphText.clip(text, bytes: 20))\"") }
            timeout = seconds
        }
        let limitsObject = try members(object["limits"] ?? .null, keys: limitKeys, what: "limits of node \"\(id)\"")
        return TaskGraphNode(
            id: id,
            objective: try string(object["objective"], "objective") ?? "",
            dependsOn: try strings(object["depends_on"], "depends_on"),
            optional: try bool(object["optional"], "optional") ?? false,
            effect: effect,
            tools: try strings(object["tools"], "tools"),
            inputs: try strings(object["inputs"], "inputs"),
            outputs: try outputs(object["outputs"]),
            criteria: try strings(object["criteria"], "criteria"),
            conditionalCriteria: try integers(object["conditional_criteria"], "conditional_criteria"),
            maxAttempts: try integer(object["max_attempts"], "max_attempts") ?? 0,
            limits: TaskGraphUsage(
                modelRequests: try integer(limitsObject["model_requests"], "model_requests") ?? 0,
                tokens: try integer(limitsObject["tokens"], "tokens") ?? 0,
                toolCalls: try integer(limitsObject["tool_calls"], "tool_calls") ?? 0
            ),
            timeoutSeconds: timeout
        )
    }

    private static func outputs(_ value: StrictJSONValue?) throws -> [TaskGraphOutput] {
        guard let value, value != .null else { return [] }
        guard case .array(let items) = value else { throw TaskGraphError("\"outputs\" must be an array") }
        return try items.map { item in
            let object = try members(item, keys: outputKeys, what: "output")
            return TaskGraphOutput(name: try string(object["name"], "output name") ?? "", type: try string(object["type"], "output type") ?? "")
        }
    }

    private static func members(_ value: StrictJSONValue, keys: Set<String>, what: String) throws -> [String: StrictJSONValue] {
        guard case .object(let pairs) = value else { throw TaskGraphError("the \(what) must be a JSON object") }
        var result: [String: StrictJSONValue] = [:]
        for (key, item) in pairs {
            guard keys.contains(key) else { throw TaskGraphError("unknown field \"\(TaskGraphText.clip(key, bytes: 40))\" in the \(what)") }
            result[key] = item
        }
        return result
    }

    private static func string(_ value: StrictJSONValue?, _ field: String) throws -> String? {
        switch value {
        case nil, .null?: return nil
        case .string(let text)?: return text
        default: throw TaskGraphError("\"\(field)\" must be a string")
        }
    }

    private static func integer(_ value: StrictJSONValue?, _ field: String) throws -> Int? {
        switch value {
        case nil, .null?: return nil
        case .integer(let number)?: return number
        default: throw TaskGraphError("\"\(field)\" must be a whole number")
        }
    }

    private static func bool(_ value: StrictJSONValue?, _ field: String) throws -> Bool? {
        switch value {
        case nil, .null?: return nil
        case .bool(let flag)?: return flag
        default: throw TaskGraphError("\"\(field)\" must be true or false")
        }
    }

    private static func strings(_ value: StrictJSONValue?, _ field: String) throws -> [String] {
        switch value {
        case nil, .null?: return []
        case .array(let items)?:
            return try items.map { item in
                guard case .string(let text) = item else { throw TaskGraphError("\"\(field)\" must list strings") }
                return text
            }
        default: throw TaskGraphError("\"\(field)\" must be an array")
        }
    }

    private static func integers(_ value: StrictJSONValue?, _ field: String) throws -> [Int] {
        switch value {
        case nil, .null?: return []
        case .array(let items)?:
            return try items.map { item in
                guard case .integer(let number) = item else { throw TaskGraphError("\"\(field)\" must list whole numbers") }
                return number
            }
        default: throw TaskGraphError("\"\(field)\" must be an array")
        }
    }
}

/// Go-style durations ("90s", "2m", "1m30s", "1h"), as the planner writes them.
nonisolated enum TaskGraphDuration {
    static func seconds(_ text: String) -> Int? {
        var total = 0
        var digits = ""
        guard !text.isEmpty, text.count <= 16 else { return nil }
        for character in text {
            if character.isASCII, character.isNumber {
                digits.append(character)
                continue
            }
            guard let value = Int(digits) else { return nil }
            digits = ""
            switch character {
            case "h": total += value * 3_600
            case "m": total += value * 60
            case "s": total += value
            default: return nil
            }
        }
        guard digits.isEmpty, total > 0, total <= 24 * 3_600 else { return nil }
        return total
    }
}

// MARK: - Validated graph

/// A validated plan. Immutable: every accessor returns a copy, and its
/// digest covers everything that was validated.
nonisolated struct TaskGraph: Equatable, Sendable {
    let spec: TaskGraphSpec
    /// Stable topological order: the smallest ready id first.
    let order: [String]
    /// SHA-256 over `TaskGraphCanonical.encode(spec)`, hex.
    let digest: String
    private let index: [String: Int]

    var id: String { spec.id }
    var goal: String { spec.goal }
    var nodes: [TaskGraphNode] { spec.nodes }

    func node(_ id: String) -> TaskGraphNode? { index[id].map { spec.nodes[$0] } }

    /// Whether any node may change state outside the run.
    var mutates: Bool { spec.nodes.contains { $0.effect != .read } }

    /// Nodes no other node depends on: the graph's results.
    var sinks: [String] {
        order.filter { id in !spec.nodes.contains { $0.dependsOn.contains(id) } }
    }

    /// Dependency depth of each node, from 1.
    var depths: [String: Int] {
        var result: [String: Int] = [:]
        for id in order {
            let node = self.node(id)!
            result[id] = (node.dependsOn.compactMap { result[$0] }.max() ?? 0) + 1
        }
        return result
    }

    /// Validates `spec` and fixes its execution order.
    init(_ spec: TaskGraphSpec, limits: TaskGraphLimits) throws {
        guard spec.version == TaskGraphSpec.schemaVersion else {
            throw TaskGraphError("version \(spec.version), want \(TaskGraphSpec.schemaVersion)")
        }
        guard Self.validID(spec.id), Self.validText(spec.goal, limits) else {
            throw TaskGraphError("the graph needs a short id and a bounded goal")
        }
        guard !spec.nodes.isEmpty, spec.nodes.count <= limits.nodes else {
            throw TaskGraphError("\(spec.nodes.count) nodes, want 1 to \(limits.nodes)")
        }
        var index: [String: Int] = [:]
        for (position, node) in spec.nodes.enumerated() {
            guard index[node.id] == nil else { throw TaskGraphError("duplicate node \"\(node.id)\"") }
            try Self.check(node, limits: limits)
            index[node.id] = position
        }
        var edges = 0
        for node in spec.nodes {
            var seen = Set<String>()
            for dependency in node.dependsOn {
                guard index[dependency] != nil, dependency != node.id, seen.insert(dependency).inserted else {
                    throw TaskGraphError("node \"\(node.id)\": missing, repeated or self dependency \"\(TaskGraphText.clip(dependency, bytes: 64))\"")
                }
            }
            edges += node.dependsOn.count
            var inputs = Set<String>()
            for input in node.inputs {
                let parts = input.split(separator: "/", maxSplits: 1, omittingEmptySubsequences: false).map(String.init)
                guard parts.count == 2, seen.contains(parts[0]),
                      spec.nodes[index[parts[0]]!].outputs.contains(where: { $0.name == parts[1] }),
                      inputs.insert(input).inserted else {
                    throw TaskGraphError("node \"\(node.id)\": input \"\(TaskGraphText.clip(input, bytes: 80))\" is not a declared output of a dependency")
                }
            }
        }
        guard edges <= limits.edges else { throw TaskGraphError("\(edges) edges, over \(limits.edges)") }
        let order = try Self.sort(spec, index: index, maxDepth: limits.depth)
        let encoded = TaskGraphCanonical.encode(spec)
        guard encoded.utf8.count <= limits.bytes else { throw TaskGraphError("the plan is over the \(limits.bytes) byte limit") }
        self.spec = spec
        self.index = index
        self.order = order
        self.digest = TaskGraphCanonical.sha256(encoded)
    }

    private static func check(_ node: TaskGraphNode, limits: TaskGraphLimits) throws {
        guard validID(node.id) else { throw TaskGraphError("node id \"\(TaskGraphText.clip(node.id, bytes: 64))\": want 1 to 64 letters, digits, - or _") }
        guard validText(node.objective, limits) else { throw TaskGraphError("node \"\(node.id)\" needs a bounded objective") }
        guard !node.criteria.isEmpty, node.criteria.count <= limits.criteria else {
            throw TaskGraphError("node \"\(node.id)\": \(node.criteria.count) criteria, want 1 to \(limits.criteria)")
        }
        guard node.criteria.allSatisfy({ validText($0, limits) }) else {
            throw TaskGraphError("node \"\(node.id)\" has an empty or oversize criterion")
        }
        var conditional = Set<Int>()
        for number in node.conditionalCriteria {
            guard (1...node.criteria.count).contains(number), conditional.insert(number).inserted else {
                throw TaskGraphError("node \"\(node.id)\": conditional criterion \(number) is not a distinct criterion number from 1 to \(node.criteria.count)")
            }
        }
        guard conditional.count < node.criteria.count else {
            throw TaskGraphError("node \"\(node.id)\": at least one criterion must be mandatory")
        }
        guard (0...limits.attempts).contains(node.maxAttempts) else {
            throw TaskGraphError("node \"\(node.id)\": max_attempts must be 0 to \(limits.attempts)")
        }
        guard node.limits.modelRequests > 0, node.limits.tokens > 0, node.limits.toolCalls >= 0 else {
            throw TaskGraphError("node \"\(node.id)\" needs positive request and token limits")
        }
        if let timeout = node.timeoutSeconds, timeout <= 0 { throw TaskGraphError("node \"\(node.id)\": invalid timeout") }
        var tools = Set<String>()
        for tool in node.tools {
            guard validToolName(tool), tools.insert(tool).inserted else {
                throw TaskGraphError("node \"\(node.id)\": bad or repeated tool \"\(TaskGraphText.clip(tool, bytes: 64))\"")
            }
        }
        var names = Set<String>()
        for output in node.outputs {
            guard validID(output.name), names.insert(output.name).inserted else {
                throw TaskGraphError("node \"\(node.id)\": bad or repeated output \"\(TaskGraphText.clip(output.name, bytes: 64))\"")
            }
            guard output.type == "text" else {
                throw TaskGraphError("node \"\(node.id)\" asks for a \"\(TaskGraphText.clip(output.type, bytes: 32))\" output; only text outputs are supported")
            }
        }
    }

    /// Topological order taking the smallest ready id first, so the order
    /// depends only on the graph; rejects cycles and over-deep plans.
    private static func sort(_ spec: TaskGraphSpec, index: [String: Int], maxDepth: Int) throws -> [String] {
        var depth: [String: Int] = [:]
        var order: [String] = []
        let ids = spec.nodes.map(\.id).sorted()
        while order.count < ids.count {
            var progressed = false
            for id in ids where depth[id] == nil {
                let dependencies = spec.nodes[index[id]!].dependsOn
                guard dependencies.allSatisfy({ depth[$0] != nil }) else { continue }
                let level = (dependencies.compactMap { depth[$0] }.max() ?? 0) + 1
                guard level <= maxDepth else { throw TaskGraphError("dependency chain deeper than \(maxDepth)") }
                depth[id] = level
                order.append(id)
                progressed = true
                break
            }
            guard progressed else { throw TaskGraphError("dependency cycle") }
        }
        return order
    }

    static func validID(_ text: String) -> Bool {
        !text.isEmpty && text.utf8.count <= 64 && text.unicodeScalars.allSatisfy { scalar in
            scalar.isASCII && (CharacterSet.alphanumerics.contains(scalar) || scalar == "-" || scalar == "_")
        }
    }

    /// Built-in names and the app's own `mcp_…` names: ASCII letters,
    /// digits, `_` and `-`, at most 128 bytes.
    static func validToolName(_ text: String) -> Bool {
        !text.isEmpty && text.utf8.count <= 128 && text.unicodeScalars.allSatisfy { scalar in
            scalar.isASCII && (CharacterSet.alphanumerics.contains(scalar) || scalar == "-" || scalar == "_")
        }
    }

    private static func validText(_ text: String, _ limits: TaskGraphLimits) -> Bool {
        !text.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty && text.utf8.count <= limits.textBytes
    }

    /// Refuses a node that names a tool the app does not offer, or a read
    /// node that names a tool not known to change nothing. A plan's own
    /// effect label never makes a tool safe.
    func checkCapabilities(allowed: Set<String>, readOnly: Set<String>) throws {
        for id in order {
            let node = self.node(id)!
            for tool in node.tools {
                guard allowed.contains(tool) else {
                    throw TaskGraphError("node \"\(id)\" asks for \"\(tool)\", which is not available")
                }
                if node.effect == .read, !readOnly.contains(tool) {
                    throw TaskGraphError("node \"\(id)\" is declared read but \"\(tool)\" is not read-only")
                }
            }
        }
    }

    /// A copy with every node's limits replaced by `limits`, revalidated.
    func replacingLimits(_ limits: TaskGraphUsage, graphLimits: TaskGraphLimits) throws -> TaskGraph {
        var spec = self.spec
        for index in spec.nodes.indices { spec.nodes[index].limits = limits }
        return try TaskGraph(spec, limits: graphLimits)
    }
}

// MARK: - Canonical encoding

/// The documented, deterministic encoding a plan's digest is computed over.
///
/// `llmtui-ios-taskgraph-v1\n` followed by JSON with: object keys in the
/// order written below (which is sorted), no whitespace, strings in Unicode
/// NFC with `"`, `\` and U+0000-U+001F escaped as `\"`, `\\` and `\u00XX`
/// (lowercase hex) and everything else as UTF-8, integers in decimal, and a
/// missing timeout as `null`. It does not match the terminal app's digests,
/// which hash Go's JSON encoding; plans are never exchanged between them.
nonisolated enum TaskGraphCanonical {
    static let tag = "llmtui-ios-taskgraph-v1\n"

    static func encode(_ spec: TaskGraphSpec) -> String {
        var out = tag
        out += "{\"goal\":" + string(spec.goal)
        out += ",\"id\":" + string(spec.id)
        out += ",\"nodes\":[" + spec.nodes.map(node).joined(separator: ",") + "]"
        out += ",\"version\":\(spec.version)}"
        return out
    }

    private static func node(_ node: TaskGraphNode) -> String {
        var out = "{\"conditional_criteria\":[" + node.conditionalCriteria.map(String.init).joined(separator: ",") + "]"
        out += ",\"criteria\":" + strings(node.criteria)
        out += ",\"depends_on\":" + strings(node.dependsOn)
        out += ",\"effect\":" + string(node.effect.rawValue)
        out += ",\"id\":" + string(node.id)
        out += ",\"inputs\":" + strings(node.inputs)
        out += ",\"limits\":{\"model_requests\":\(node.limits.modelRequests),\"tokens\":\(node.limits.tokens),\"tool_calls\":\(node.limits.toolCalls)}"
        out += ",\"max_attempts\":\(node.maxAttempts)"
        out += ",\"objective\":" + string(node.objective)
        out += ",\"optional\":" + (node.optional ? "true" : "false")
        out += ",\"outputs\":[" + node.outputs.map { "{\"name\":\(string($0.name)),\"type\":\(string($0.type))}" }.joined(separator: ",") + "]"
        out += ",\"timeout_seconds\":" + (node.timeoutSeconds.map(String.init) ?? "null")
        out += ",\"tools\":" + strings(node.tools)
        return out + "}"
    }

    private static func strings(_ values: [String]) -> String {
        "[" + values.map(string).joined(separator: ",") + "]"
    }

    static func string(_ value: String) -> String {
        var out = "\""
        for scalar in value.precomposedStringWithCanonicalMapping.unicodeScalars {
            switch scalar {
            case "\"": out += "\\\""
            case "\\": out += "\\\\"
            case let s where s.value < 0x20: out += String(format: "\\u%04x", s.value)
            default: out.unicodeScalars.append(scalar)
            }
        }
        return out + "\""
    }

    static func sha256(_ text: String) -> String {
        SHA256.hash(data: Data(text.utf8)).map { String(format: "%02x", $0) }.joined()
    }
}
