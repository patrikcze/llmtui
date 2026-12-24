#if DEBUG
import Foundation

/// For UI tests only, and not in Release: `-llmtui-ui-test-local` starts the
/// app with empty temporary storage, no servers and a scripted engine in
/// place of Apple's model. A message containing "slow" streams until it is
/// stopped, so a test can press Stop.
enum LocalUITestSupport {
    static let argument = "-llmtui-ui-test-local"

    @MainActor static func model() -> MobileAppModel? {
        guard ProcessInfo.processInfo.arguments.contains(argument) else { return nil }
        let base = FileManager.default.temporaryDirectory.appending(path: "ui-test-\(UUID().uuidString)")
        let defaults = UserDefaults(suiteName: "ui-test-\(UUID().uuidString)") ?? .standard
        let model = MobileAppModel(
            conversationStore: MobileConversationStore(directory: base.appending(path: "Conversations")),
            documentStore: DocumentStore(root: base.appending(path: "Attachments")),
            graphStore: TaskGraphStore(directory: base.appending(path: "Graphs")),
            localModels: LocalModelManager(store: LocalModelStore(root: base.appending(path: "Models")), defaults: defaults),
            localRuntime: LocalRuntimeCoordinator { _ in ScriptedEngine() },
            localDefaults: defaults
        )
        model.profiles = []
        model.activeProfileID = nil
        model.checkSystemModel = { .ready }
        return model
    }

    private nonisolated final class ScriptedEngine: LocalEngine {
        func load(_ model: LocalEngineModel) async throws {}
        func unload() async {}
        func generate(
            _ request: LocalTurnRequest, gate: LocalComputeGate,
            emit: @escaping @Sendable (LocalEvent) async -> Void
        ) async throws -> LocalTurnOutcome {
            let prompt = request.messages.last?.text ?? ""
            let turns = request.messages.count / 2 + 1
            var text = "Scripted reply \(turns) to: \(prompt)"
            await emit(.replace(text))
            guard prompt.contains("slow"), turns == 1 else { return LocalTurnOutcome(finish: .complete) }
            while true {
                try await gate.pass()
                try await Task.sleep(for: .milliseconds(100))
                text += " more"
                await emit(.replace(text))
            }
        }
    }
}
#endif
