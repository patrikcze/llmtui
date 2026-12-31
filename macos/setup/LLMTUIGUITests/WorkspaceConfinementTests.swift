import Foundation
import Testing
@testable import LLMTUIGUI

/// The workspace boundary for searches and new files, and the output of
/// commands. Everything stays in temporary folders.
@MainActor
struct WorkspaceConfinementTests {
    private func withFolders(_ body: (_ workspace: URL, _ outside: URL) async throws -> Void) async throws {
        let base = FileManager.default.temporaryDirectory.appending(path: "confine-\(UUID().uuidString)")
        let workspace = base.appending(path: "work"), outside = base.appending(path: "work-other")
        for folder in [workspace, outside] { try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true) }
        defer { try? FileManager.default.removeItem(at: base) }
        try await body(workspace, outside)
    }

    private func call(_ name: String, _ arguments: [String: Any], in workspace: URL) async throws -> ToolResult {
        await ToolRegistry.shared.execute(
            name: name,
            arguments: try JSONSerialization.data(withJSONObject: arguments),
            context: ToolExecutionContext(workspaceURL: workspace, timeout: .seconds(5)),
            toolCallID: "test"
        )
    }

    @Test func grepReadsNothingThroughLinksOutOfTheWorkspace() async throws {
        try await withFolders { workspace, outside in
            let files = FileManager.default
            try "needle outside".write(to: outside.appending(path: "private.txt"), atomically: true, encoding: .utf8)
            try files.createDirectory(at: workspace.appending(path: "src"), withIntermediateDirectories: true)
            try "needle inside".write(to: workspace.appending(path: "src/a.txt"), atomically: true, encoding: .utf8)
            try files.createSymbolicLink(at: workspace.appending(path: "file-link.txt"), withDestinationURL: outside.appending(path: "private.txt"))
            try files.createSymbolicLink(at: workspace.appending(path: "folder-link"), withDestinationURL: outside)
            try files.createSymbolicLink(at: workspace.appending(path: "src/loop"), withDestinationURL: workspace)
            try files.createSymbolicLink(at: workspace.appending(path: "inside-link.txt"), withDestinationURL: workspace.appending(path: "src/a.txt"))

            let result = try await call("grep", ["pattern": "needle"], in: workspace)
            #expect(!result.isError)
            #expect(!result.content.contains("outside"))
            #expect(result.content.contains("a.txt:1: needle inside"))
        }
    }

    @Test func writingThroughALinkedAncestorCreatesNothingOutside() async throws {
        try await withFolders { workspace, outside in
            let files = FileManager.default
            try files.createSymbolicLink(at: workspace.appending(path: "link"), withDestinationURL: outside)
            try files.createSymbolicLink(at: workspace.appending(path: "dangling"), withDestinationURL: outside.appending(path: "later"))
            for path in ["link/new/deep/file.txt", "link/file.txt", "dangling/file.txt", "dangling"] {
                let result = try await call("write_file", ["path": path, "content": "x"], in: workspace)
                #expect(result.isError, "\(path)")
            }
            #expect(try files.contentsOfDirectory(atPath: outside.path).isEmpty)

            // Ordinary nested files still work, also through a link that stays inside.
            try files.createDirectory(at: workspace.appending(path: "real"), withIntermediateDirectories: true)
            try files.createSymbolicLink(at: workspace.appending(path: "alias"), withDestinationURL: workspace.appending(path: "real"))
            for path in ["a/b/c/file.txt", "alias/new/file.txt"] {
                let result = try await call("write_file", ["path": path, "content": "x"], in: workspace)
                #expect(!result.isError, "\(path)")
            }
            #expect(files.fileExists(atPath: workspace.appending(path: "real/new/file.txt").path))
        }
    }

    @Test func commandOutputKeepsItsOrderAndItsEnd() async throws {
        try await withFolders { workspace, _ in
            let script = "i=0; while [ $i -lt 400 ]; do printf 'řádek %s\\n' $i; i=$((i+1)); done"
            let expected = (0..<400).map { "řádek \($0)" }.joined(separator: "\n")
            for _ in 0..<15 {
                let result = try await call("run_command", ["command": "sh", "arguments": ["-c", script]], in: workspace)
                try #require(result.content.contains(expected))
            }
        }
    }

    @Test func commandErrorsStayApartFromItsOutput() async throws {
        try await withFolders { workspace, _ in
            let result = try await call("run_command", ["command": "sh", "arguments": ["-c", "echo one; echo problem >&2; echo two"]], in: workspace)
            #expect(result.content.contains("one\ntwo\n"))
            #expect(result.content.contains("[stderr]\nproblem"))
        }
    }

    @Test func longCommandOutputIsBoundedAndDoesNotBlock() async throws {
        try await withFolders { workspace, _ in
            let result = try await call("run_command", ["command": "sh", "arguments": ["-c", "yes žluťoučký | head -c 3000001; echo done >&2"], "timeout_seconds": 20], in: workspace)
            #expect(!result.isError)
            #expect(result.content.utf8.count < 70_000)
            #expect(result.content.contains("truncated"))
            #expect(result.content.contains("[stderr]\ndone"))
            #expect(!result.content.contains("\u{FFFD}"))
        }
    }

    @Test func aChildThatKeepsTheOutputOpenDoesNotHoldTheCommand() async throws {
        try await withFolders { workspace, _ in
            let result = try await call("run_command", ["command": "sh", "arguments": ["-c", "sleep 300 & echo $!"]], in: workspace)
            let child = try #require(result.content.split(separator: "\n").last.flatMap { pid_t($0) }, "\(result.content)")
            defer { kill(child, SIGKILL) }
            // Still running, so the command did not wait for it. A time limit
            // would also count the time a busy machine holds up the tests.
            #expect(kill(child, 0) == 0)
        }
    }
}
