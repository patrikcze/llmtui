import Foundation

/// How a downloaded model picks its next word. Each catalog entry carries
/// its publisher's recommendation; both engines use it.
nonisolated struct LocalSampling: Codable, Equatable, Sendable {
    let temperature: Float
    let topP: Float
    let topK: Int
    let minP: Float
    let presencePenalty: Float
    let repeatPenalty: Float
    static let penaltyWindow = 64
}

/// The Bonsai chat format with thinking off, for the engine that has no
/// template processor (llama.cpp's C API cannot pass the template's
/// options). Tests compare it with the official template's output.
nonisolated enum BonsaiTemplate {
    static let endOfTurn = "<|im_end|>"

    static func render(_ messages: [LocalPromptMessage], instructions: String) -> String {
        var text = ""
        if !instructions.isEmpty { text += turn("system", instructions) }
        for message in messages { text += turn(message.role.rawValue, message.role == .assistant ? answer(message.text) : message.text) }
        return text + "<|im_start|>assistant\n<think>\n\n</think>\n\n"
    }

    /// Control tokens typed or pasted into a message must stay text: left
    /// alone, the tokenizer would read them as real turn boundaries. A
    /// zero-width space inside breaks the match without changing how the
    /// text looks. Every `<|name|>` counts, since each model has its own.
    static func neutralized(_ text: String) -> String {
        guard text.contains("<|") else { return text }
        return text.replacingOccurrences(of: #"<\|(\w+)\|>"#, with: "<\u{200B}|$1|>", options: .regularExpression)
    }

    private static func turn(_ role: String, _ content: String) -> String {
        "<|im_start|>\(role)\n\(neutralized(content).trimmingWhitespace())\(endOfTurn)\n"
    }

    /// The template drops reasoning from earlier replies.
    private static func answer(_ text: String) -> String {
        let trimmed = text.trimmingWhitespace()
        guard let end = trimmed.range(of: "</think>", options: .backwards) else { return trimmed }
        return String(trimmed[end.upperBound...].drop { $0 == "\n" })
    }
}

nonisolated private extension String {
    func trimmingWhitespace() -> String {
        guard let first = firstIndex(where: { !$0.isWhitespace }), let last = lastIndex(where: { !$0.isWhitespace }) else { return "" }
        return String(self[first...last])
    }
}
