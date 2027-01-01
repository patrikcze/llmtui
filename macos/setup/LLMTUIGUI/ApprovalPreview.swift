import Foundation
import SwiftUI

/// One labeled part of what a tool call would do, for the approval sheet.
struct ApprovalDetail: Equatable {
    let label: String
    let text: String
}

/// The buttons of the approval sheet. Return is not a shortcut for anything
/// here: a key pressed for another reason must not run a command.
enum ApprovalButton {
    case approve, reject

    var shortcut: KeyboardShortcut? {
        self == .reject ? .cancelAction : nil
    }
}

/// Describes a tool call completely enough to decide about it. Whatever is
/// left out or changed for display is said in the text itself.
enum ApprovalPreview {
    static let longestText = 20_000

    static func details(name: String, arguments: String, workspace: URL?) -> [ApprovalDetail] {
        guard let object = (try? JSONSerialization.jsonObject(with: Data(arguments.utf8))) as? [String: Any] else {
            return arguments.isEmpty ? [] : [ApprovalDetail(label: "Arguments (not readable as JSON)", text: block(arguments))]
        }
        var rest = object
        var details: [ApprovalDetail] = []
        if name == "run_command" {
            details.append(ApprovalDetail(label: "Program", text: line(object["command"] as? String ?? "(missing)", hidingKeys: false)))
            let values = object["arguments"] as? [Any] ?? []
            let texts = values.compactMap { $0 as? String }
            if texts.isEmpty { details.append(ApprovalDetail(label: "Arguments", text: "none")) }
            details += texts.enumerated().map { ApprovalDetail(label: "Argument \($0 + 1)", text: quoted($1)) }
            let ignored = values.count - texts.count
            if ignored > 0 {
                details.append(ApprovalDetail(label: "Note", text: "\(ignored) argument\(ignored == 1 ? " is" : "s are") not text and will be left out."))
            }
            details += place("Runs in", object["working_directory"] as? String ?? ".", workspace: workspace)
            for key in ["command", "arguments", "working_directory"] { rest[key] = nil }
        } else if let path = object["path"] as? String {
            let isNew = name == "write_file"
            details += place("File", path, workspace: workspace, allowMissing: isNew)
            if isNew, let workspace, let url = try? WorkspacePath.resolve(path, workspace: workspace, allowMissing: true) {
                let exists = FileManager.default.fileExists(atPath: url.path)
                details.append(ApprovalDetail(label: "Effect", text: exists ? "replaces the existing file" : "creates a new file"))
            }
            rest["path"] = nil
        } else if name == "web_fetch" {
            // Nothing is covered: what the address carries is what to review.
            details.append(ApprovalDetail(label: "Address", text: line(object["url"] as? String ?? "(missing)", hidingKeys: false)))
            rest["url"] = nil
        }
        // Everything else the model sent, in a fixed order, so nothing that
        // changes the effect goes unmentioned.
        return details + fields(rest)
    }

    private static let order = [
        "operation", "start_line", "end_line", "old_text", "new_text", "replace_all", "edits", "content",
        "text", "tags", "id", "timeout_seconds", "max_chars"
    ]

    /// Labels are the app's own words. A name the model made up is shown as
    /// text, where it cannot pass for one of them.
    private static func fields(_ object: [String: Any], prefix: String = "") -> [ApprovalDetail] {
        order.filter { object[$0] != nil }.flatMap { describe(object[$0]!, label: prefix + $0) }
            + object.keys.filter { !order.contains($0) }.sorted().map { key in
                let value = describe(object[key]!, label: "").map(\.text).joined(separator: "\n")
                return ApprovalDetail(label: prefix.isEmpty ? "Other argument" : prefix + "other argument", text: quoted(key) + " = " + value)
            }
    }

    private static func describe(_ value: Any, label: String) -> [ApprovalDetail] {
        switch value {
        case let text as String:
            return [ApprovalDetail(label: label, text: block(text))]
        case let list as [[String: Any]]:
            return list.enumerated().flatMap { index, item in
                fields(item, prefix: "\(label) \(index + 1), ")
            }
        case let number as NSNumber where CFGetTypeID(number) == CFBooleanGetTypeID():
            return [ApprovalDetail(label: label, text: number.boolValue ? "yes" : "no")]
        case let number as NSNumber:
            return [ApprovalDetail(label: label, text: number.stringValue)]
        default:
            let data = (try? JSONSerialization.data(withJSONObject: value, options: [.sortedKeys, .fragmentsAllowed])) ?? Data()
            return [ApprovalDetail(label: label, text: block(String(decoding: data, as: UTF8.self)))]
        }
    }

    /// The path as it was given, and where the tool will find it.
    private static func place(_ label: String, _ path: String, workspace: URL?, allowMissing: Bool = false) -> [ApprovalDetail] {
        let given = ApprovalDetail(label: label, text: line(path, hidingKeys: false))
        guard let workspace else { return [given] }
        let real = try? WorkspacePath.resolve(path, workspace: workspace, allowMissing: allowMissing)
        return [given, ApprovalDetail(
            label: "Resolves to",
            text: real.map { line($0.path, hidingKeys: false) } ?? "nothing in the workspace, so the call will be refused"
        )]
    }

    // MARK: Text

    /// A value on one line, with line breaks and invisible characters spelled out.
    private static func line(_ text: String, hidingKeys: Bool = true) -> String {
        shortened(visible(hidingKeys ? hidingSecrets(text) : text, multiline: false))
    }

    private static func quoted(_ text: String) -> String {
        "\"" + line(text.replacingOccurrences(of: "\\", with: "\\\\").replacingOccurrences(of: "\"", with: "\\\"")) + "\""
    }

    private static func block(_ text: String) -> String {
        text.isEmpty ? "(empty)" : shortened(visible(hidingSecrets(text), multiline: true))
    }

    private static func shortened(_ text: String) -> String {
        let extra = text.count - longestText
        guard extra > 0 else { return text }
        return text.prefix(longestText * 3 / 4) + "\n[… \(extra) characters are not shown …]\n" + text.suffix(longestText / 4)
    }

    private static func visible(_ text: String, multiline: Bool) -> String {
        var result = ""
        for scalar in text.unicodeScalars {
            switch scalar {
            case "\n": result += multiline ? "\n" : "\\n"
            case "\t": result += multiline ? "\t" : "\\t"
            // Joiners are part of ordinary emoji and scripts.
            case "\u{200C}", "\u{200D}": result.unicodeScalars.append(scalar)
            default:
                switch scalar.properties.generalCategory {
                case .control, .format, .lineSeparator, .paragraphSeparator, .privateUse:
                    result += "\\u{" + String(scalar.value, radix: 16, uppercase: true) + "}"
                default: result.unicodeScalars.append(scalar)
                }
            }
        }
        return result
    }

    /// Covers access keys, recognized by their exact form, and keeps their
    /// ends. The program and paths are never covered, and a name that only
    /// starts like a key stays readable.
    private static func hidingSecrets(_ text: String) -> String {
        let forms = [
            "gh[pousr]_[A-Za-z0-9]{36}", "github_pat_[A-Za-z0-9]{22}_[A-Za-z0-9]{59}", "AKIA[A-Z0-9]{16}",
            "AIza[A-Za-z0-9_-]{35}", "npm_[A-Za-z0-9]{36}", "glpat-[A-Za-z0-9_-]{20}", "sk-(?:proj-|ant-[a-z0-9]+-)?[A-Za-z0-9]{40,}"
        ]
        guard let regex = try? NSRegularExpression(pattern: "(?<![A-Za-z0-9_-])(?:" + forms.joined(separator: "|") + ")(?![A-Za-z0-9_-])") else { return text }
        var result = text
        for match in regex.matches(in: text, range: NSRange(text.startIndex..., in: text)).reversed() {
            guard let range = Range(match.range, in: result) else { continue }
            let key = result[range]
            result.replaceSubrange(range, with: key.prefix(4) + "[key hidden]" + key.suffix(4))
        }
        return result
    }
}
