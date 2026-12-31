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
            details.append(ApprovalDetail(label: "Program", text: line(object["command"] as? String ?? "(missing)")))
            let values = object["arguments"] as? [Any] ?? []
            let texts = values.compactMap { $0 as? String }
            if texts.isEmpty { details.append(ApprovalDetail(label: "Arguments", text: "none")) }
            details += texts.enumerated().map { ApprovalDetail(label: "Argument \($0 + 1)", text: quoted($1)) }
            let ignored = values.count - texts.count
            if ignored > 0 {
                details.append(ApprovalDetail(label: "Note", text: "\(ignored) argument\(ignored == 1 ? " is" : "s are") not text and will be left out."))
            }
            let folder = object["working_directory"] as? String ?? "."
            details.append(ApprovalDetail(label: "Runs in", text: line(location(folder, workspace: workspace))))
            for key in ["command", "arguments", "working_directory"] { rest[key] = nil }
        } else if let path = object["path"] as? String {
            details.append(ApprovalDetail(label: "File", text: line(location(path, workspace: workspace))))
            if name == "write_file" {
                let exists = workspace.map { FileManager.default.fileExists(atPath: absolute(path, workspace: $0)) } ?? false
                details.append(ApprovalDetail(label: "Effect", text: exists ? "replaces the existing file" : "creates a new file"))
            }
            rest["path"] = nil
        }
        // Everything else the model sent, in a fixed order, so nothing that
        // changes the effect goes unmentioned.
        let order = ["operation", "start_line", "end_line", "old_text", "new_text", "replace_all", "edits", "content"]
        let keys = order.filter { rest[$0] != nil } + rest.keys.filter { !order.contains($0) }.sorted()
        for key in keys { details += describe(rest[key]!, label: key) }
        return details
    }

    private static func describe(_ value: Any, label: String) -> [ApprovalDetail] {
        switch value {
        case let text as String:
            return [ApprovalDetail(label: label, text: block(text))]
        case let list as [[String: Any]]:
            return list.enumerated().flatMap { index, item in
                item.keys.sorted(by: >).flatMap { describe(item[$0]!, label: "\(label) \(index + 1), \($0)") }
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

    private static func absolute(_ path: String, workspace: URL) -> String {
        path.hasPrefix("/") ? path : workspace.appendingPathComponent(path).standardizedFileURL.path
    }

    /// Where a path really leads, when that can be told.
    private static func location(_ path: String, workspace: URL?) -> String {
        guard let workspace else { return path }
        let full = absolute(path, workspace: workspace)
        return WorkspaceFiles.destination(for: full) ?? full
    }

    // MARK: Text

    /// A value on one line, with line breaks and invisible characters spelled out.
    private static func line(_ text: String) -> String {
        shortened(visible(hidingSecrets(text), multiline: false))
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

    /// Covers access keys with a known form. Only letters, digits, "-" and
    /// "_" are ever covered, so nothing that could act on its own is hidden.
    private static func hidingSecrets(_ text: String) -> String {
        text.replacingOccurrences(
            of: #"\b(sk-|gh[pousr]_|github_pat_|glpat-|npm_|xox[a-z]-|AKIA|AIza)[A-Za-z0-9_-]{12,}"#,
            with: "$1[key hidden]",
            options: .regularExpression
        )
    }
}
