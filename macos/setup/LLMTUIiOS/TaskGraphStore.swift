import Foundation

/// Saves one graph checkpoint per conversation, only when Settings › Task
/// Graphs › Save Checkpoints is on. Files are local, written atomically with
/// iOS data protection, size-limited, and deleted with their conversation.
/// A loaded checkpoint is untrusted: `TaskGraphRun.restore` revalidates it.
nonisolated struct TaskGraphStore: Sendable {
    static let maxBytes = 128 * 1_024
    let directory: URL

    init(directory: URL? = nil) {
        self.directory = directory
            ?? URL.applicationSupportDirectory.appending(path: "TaskGraphs", directoryHint: .isDirectory)
    }

    /// Writes `checkpoint`, refusing an oversize one or a plan whose text
    /// looks like it holds a credential.
    func save(_ checkpoint: TaskGraphCheckpoint) throws {
        let texts = [checkpoint.spec.goal] + checkpoint.spec.nodes.flatMap { [$0.objective] + $0.criteria }
        guard !texts.contains(where: TaskGraphSecrets.containsSecret) else {
            throw TaskGraphError("the plan text looks like it contains a credential, so it is not saved")
        }
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys]
        let data = try encoder.encode(checkpoint)
        guard data.count <= Self.maxBytes else { throw TaskGraphError("the checkpoint is over \(Self.maxBytes / 1_024) KB") }
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        try data.write(to: url(for: checkpoint.conversationID), options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
    }

    /// The conversation's checkpoint, if one exists and decodes; one written
    /// for another conversation is refused.
    func load(_ conversationID: UUID) throws -> TaskGraphCheckpoint? {
        let file = url(for: conversationID)
        guard FileManager.default.fileExists(atPath: file.path) else { return nil }
        let size = (try FileManager.default.attributesOfItem(atPath: file.path)[.size] as? Int) ?? 0
        guard size <= Self.maxBytes else { throw TaskGraphRunError.corruptCheckpoint("the file is too large") }
        let checkpoint: TaskGraphCheckpoint
        do {
            checkpoint = try JSONDecoder().decode(TaskGraphCheckpoint.self, from: Data(contentsOf: file))
        } catch {
            throw TaskGraphRunError.corruptCheckpoint("it could not be read")
        }
        guard checkpoint.conversationID == conversationID else { throw TaskGraphRunError.corruptCheckpoint("it belongs to another chat") }
        return checkpoint
    }

    func delete(_ conversationID: UUID) {
        try? FileManager.default.removeItem(at: url(for: conversationID))
    }

    /// Removes checkpoints of chats that no longer exist.
    func removeOrphans(keeping ids: Set<UUID>) {
        guard let urls = try? FileManager.default.contentsOfDirectory(at: directory, includingPropertiesForKeys: nil) else { return }
        for url in urls where url.pathExtension == "json" {
            guard let id = UUID(uuidString: url.deletingPathExtension().lastPathComponent), ids.contains(id) else {
                try? FileManager.default.removeItem(at: url)
                continue
            }
        }
    }

    private func url(for id: UUID) -> URL {
        directory.appending(path: "\(id.uuidString).json")
    }
}

/// The graph shown on its chat message: bounded metadata only, saved with
/// the chat. Results of intermediate steps are not kept here.
nonisolated struct MobileTaskGraphRecord: Codable, Equatable, Sendable {
    enum Phase: String, Codable, Sendable {
        case planning, review, running, finished, cancelled, interrupted, failed
    }

    struct Node: Codable, Equatable, Sendable {
        var id: String
        var objective: String
        var dependsOn: [String]
        var effect: TaskGraphEffect
        var tools: [String]
        var criteria: [String]
        var conditional: [Int]
        var optional: Bool
        var state: TaskGraphNodeState
        var reason: String
        var attempts: Int
        var assessments: [TaskGraphAssessment]
    }

    var phase: Phase = .planning
    var graphID: String?
    var goal: String
    var digest: String?
    var nodes: [Node] = []
    var activeNode: String?
    var used: TaskGraphUsage = .zero
    var budget: TaskGraphUsage = .zero
    var usageEstimated = false
    var elapsed: TimeInterval = 0
    /// Set while the graph runs, to show live elapsed time.
    var startedAt: Date?
    var complete = false
    var contactsExternal = false
    /// One honest line on how it ended.
    var outcome = ""

    var verifiedCount: Int { nodes.filter { $0.state == .succeeded }.count }

    /// After a relaunch nothing is running: a run in progress is recorded
    /// as interrupted, and a plan that waited for review as not approved.
    mutating func markRelaunched() {
        switch phase {
        case .running:
            phase = .interrupted
            activeNode = nil
            startedAt = nil
            outcome = "The app closed while the task graph ran. Nothing resumes on its own."
        case .planning:
            // No plan was approved, so there is nothing to resume.
            phase = .cancelled
            outcome = "The app closed while the plan was being written. Send the task again to plan it."
        case .review:
            phase = .cancelled
            outcome = "The plan was not approved before the app closed."
        default:
            break
        }
    }
}
