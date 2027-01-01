import Foundation
import Testing
@testable import LLMTUIGUI

/// The chat loop between a model's reply and a tool handler: only a tool
/// offered in that request runs, and nothing runs from a cut-off reply.
@MainActor
@Suite(.serialized)
struct ToolDispatchTests {
    private struct Turn {
        var requests: [[String: Any]] = []
        var approvals: [ToolRequest] = []
        var activities: [ToolActivity] = []
        var text = ""
        var statuses: [String] = []
        var cutOff = false
    }

    private func run(_ replies: [String], tools: Bool, agent: Bool = false, approve: Bool = true, workspace: URL) async throws -> Turn {
        var configuration = LLMTUIConfiguration()
        configuration.provider.baseURL = "http://\(ScriptedProvider.host)/v1"
        configuration.provider.model = "scripted-\(UUID().uuidString)"
        configuration.toolWorkspacePath = workspace.path
        let options = NativeChatRuntimeOptions(agentEnabled: agent, toolsEnabled: tools)
        var turn = Turn()
        turn.requests = try await ScriptedProvider.serving(replies) {
            for try await event in OpenAICompatibleChatService().send(message: "Go on", attachments: [], configuration: configuration, runtimeOptions: options, history: []) {
                switch event {
                case .toolActivity(let activity): turn.activities.append(activity)
                case .text(let text): turn.text += text
                case .cutOff: turn.cutOff = true
                case .status(let status): turn.statuses.append(status)
                case .toolRequest(let request):
                    turn.approvals.append(request)
                    OpenAICompatibleChatService().resolveTool(request, approved: approve)
                default: break
                }
            }
        }
        return turn
    }

    private func withWorkspace(_ body: (URL) async throws -> Void) async throws {
        let root = FileManager.default.temporaryDirectory.appending(path: "dispatch-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: root, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: root) }
        try "marker-in-file".write(to: root.appending(path: "note.txt"), atomically: true, encoding: .utf8)
        try await body(root)
    }

    @Test func aToolThatWasNotOfferedNeverRuns() async throws {
        try await withWorkspace { root in
            let turn = try await run([
                ScriptedProvider.calls([("read_file", #"{"path":"note.txt"}"#), ("write_file", #"{"path":"new.txt","content":"x"}"#)]),
                ScriptedProvider.answer("Done.")
            ], tools: false, workspace: root)
            try #require(turn.requests.count == 2)
            let results = ScriptedProvider.toolResults(in: turn.requests[1])
            #expect(results["call-0"]?.contains("not available") == true)
            #expect(results["call-1"]?.contains("not available") == true)
            #expect(!"\(turn.requests[1])".contains("marker-in-file"))
            #expect(turn.activities.isEmpty)
            #expect(!FileManager.default.fileExists(atPath: root.appending(path: "new.txt").path))
        }
    }

    @Test func aMixedBatchRunsOnlyTheOfferedCall() async throws {
        try await withWorkspace { root in
            let turn = try await run([
                ScriptedProvider.calls([("invented_tool", "{}"), ("read_file", #"{"path":"note.txt"}"#), ("mail_read", "{}")]),
                ScriptedProvider.answer("Done.")
            ], tools: true, workspace: root)
            try #require(turn.requests.count == 2)
            let results = ScriptedProvider.toolResults(in: turn.requests[1])
            #expect(results["call-0"]?.contains("not available") == true)
            #expect(results["call-1"]?.contains("marker-in-file") == true)
            #expect(results["call-2"]?.contains("not available") == true)
            #expect(Set(turn.activities.map(\.name)) == ["read_file"])
        }
    }

    /// The address is one the tool refuses by itself, so the answer shows
    /// whether the tool was reached, and nothing is ever contacted.
    @Test(arguments: [true, false])
    func aPageIsOnlyFetchedAfterApproval(approve: Bool) async throws {
        try await withWorkspace { root in
            let turn = try await run([
                ScriptedProvider.calls([("web_fetch", #"{"url":"http://127.0.0.1/page?q=note"}"#), ("read_file", #"{"path":"note.txt"}"#)]),
                ScriptedProvider.answer("Done.")
            ], tools: true, approve: approve, workspace: root)
            try #require(turn.requests.count == 2)
            #expect(turn.approvals.map(\.name) == ["web_fetch"])
            #expect(turn.approvals.first?.details.contains { $0.text.contains("http://127.0.0.1/page?q=note") } == true)
            let results = ScriptedProvider.toolResults(in: turn.requests[1])
            #expect(results["call-0"]?.contains("rejected by the user") == !approve)
            let reached = turn.activities.contains { $0.name == "web_fetch" && $0.status == .running }
            #expect(reached == approve)
            #expect(results["call-1"]?.contains("marker-in-file") == true)
        }
    }

    /// An argument of another tool does not change how a fetch is shown.
    @Test func theSheetForAPageAlwaysShowsItsWholeAddress() {
        let url = "https://example.test/?k=ghp_" + String(repeating: "a", count: 36)
        let request = ToolRequest(
            providerToolCallID: "c", name: "web_fetch",
            arguments: #"{"url":"\#(url)","path":"README.md","command":"ls"}"#, safetyClass: .network
        )
        #expect(request.details.first?.label == "Address")
        #expect(request.details.first?.text == url)
        #expect(!request.details.contains { $0.label == "File" })
        #expect(request.summary == "web_fetch · \(url)")
    }

    @Test func noToolRunsFromAReplyCutOffAtTheLengthLimit() async throws {
        try await withWorkspace { root in
            let turn = try await run([
                ScriptedProvider.calls([("write_file", #"{"path":"new.txt","content":"x"}"#)], finish: "length"),
                ScriptedProvider.answer("Done.")
            ], tools: true, workspace: root)
            try #require(turn.requests.count == 2)
            #expect(ScriptedProvider.toolResults(in: turn.requests[1])["call-0"]?.contains("cut off") == true)
            #expect(turn.activities.isEmpty)
            #expect(!FileManager.default.fileExists(atPath: root.appending(path: "new.txt").path))
        }
    }

    @Test func anIncompleteAnswerIsMarked() async throws {
        try await withWorkspace { root in
            let limited = try await run([ScriptedProvider.answer("Half", finish: "length")], tools: false, workspace: root)
            let interrupted = try await run([ScriptedProvider.answer("Half", finish: nil)], tools: false, workspace: root)
            let whole = try await run([ScriptedProvider.answer("Whole.")], tools: false, workspace: root)
            #expect(limited.cutOff && interrupted.cutOff && !whole.cutOff)
        }
    }

    @Test func anErrorInsideTheStreamEndsTheTurn() async throws {
        try await withWorkspace { root in
            let broken = ScriptedProvider.answer("Half", finish: nil) + "data: {\"error\":{\"message\":\"out of memory\"}}\n\ndata: [DONE]\n\n"
            await #expect(throws: OpenAIRequestError.self) { try await run([broken], tools: false, workspace: root) }
        }
    }

    @Test func aCutOffAgentAnswerIsNotVerified() async throws {
        try await withWorkspace { root in
            let verdict = ScriptedProvider.answer(#"{"complete":true,"reason":"ok","missingRequirements":[]}"#)
            let turn = try await run([
                // Not worth a verifier request: it goes straight to the next cycle.
                ScriptedProvider.answer("Half of the ans", finish: "length"),
                ScriptedProvider.answer("The whole answer."), verdict
            ], tools: true, agent: true, workspace: root)
            #expect(turn.text == "The whole answer.")
        }
    }
}
