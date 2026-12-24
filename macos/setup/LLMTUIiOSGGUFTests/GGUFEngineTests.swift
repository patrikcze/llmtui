import Foundation
@testable import LLMTUIiOS
import Testing

/// Deterministic checks of the llama.cpp comparison target, plus the opt-in
/// real-model suite. See Documentation/On-Device-Testing.md.
struct GGUFEngineTests {
    @Test func thisBuildOffersOnlyTheQ2File() throws {
        let entries = LocalModelCatalog.bundled().compatible
        #expect(entries.map(\.id) == ["ternary-bonsai-2-2b-gguf-q2_0"])
        let names = entries.flatMap { $0.files.map(\.path) }
        #expect(names == ["Ternary-Bonsai-2-2B-Q2_0.gguf"])
    }

    @Test func aFileThatIsNotAModelFailsWithoutCrashing() async throws {
        let entry = try #require(LocalModelCatalog.bundled().compatible.first)
        let folder = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: folder) }
        try Data("GGUF but not really".utf8).write(to: folder.appending(path: entry.weightsFile))
        let engine = GGUFLanguageEngine()
        await #expect(throws: LocalModelError.self) {
            try await engine.load(LocalEngineModel(binding: entry.binding, directory: folder, entry: entry))
        }
        await engine.unload()
        #expect(await engine.computeBackend == "none")
    }
}
