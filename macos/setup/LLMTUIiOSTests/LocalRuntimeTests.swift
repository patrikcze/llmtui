import Foundation
@testable import LLMTUIiOS
import Testing

/// The execution lease: one reply at a time, one resident model, and
/// nothing freed or replaced before the work on it has finished.
@MainActor
@Suite(.serialized)
struct LocalRuntimeTests {
    private let entry = FakePack.entry()

    private func request(_ binding: LocalModelBinding? = nil) -> LocalTurnRequest {
        LocalTurnRequest(
            generationID: UUID(), conversationID: UUID(), binding: binding ?? entry.binding, instructions: "",
            messages: [LocalPromptMessage(role: .user, text: "hi")], limits: LocalResourcePolicy.decide(LocalResourceSignals()).limits
        )
    }

    private func run(
        _ runtime: LocalRuntimeCoordinator, _ request: LocalTurnRequest? = nil, entry: LocalCatalogEntry? = nil,
        signals: @escaping () -> LocalResourceSignals = { LocalResourceSignals(headroomBytes: 1_000_000) }
    ) async throws -> LocalTurnOutcome {
        let entry = entry ?? self.entry
        return try await runtime.run(
            request ?? self.request(entry.binding), decide: { LocalResourcePolicy.decide(signals()) },
            requiredHeadroom: entry.requiredHeadroomBytes, signals: signals,
            model: { LocalEngineModel(binding: entry.binding, directory: URL(filePath: "/nowhere"), entry: entry) }, emit: { _ in }
        )
    }

    @Test func weightsAreReusedAndThenReplaced() async throws {
        let engine = FakeLocalEngine()
        let runtime = LocalRuntimeCoordinator { _ in engine }
        _ = try await run(runtime)
        #expect(runtime.phase == .ready && runtime.resident == entry.binding && runtime.inUse == nil)
        _ = try await run(runtime)
        let other = FakePack.entry("other")
        _ = try await run(runtime, entry: other)
        #expect(engine.calls == ["load fake-pack", "generate", "drained", "generate", "drained", "unload", "load other", "generate", "drained"])
        await runtime.unload()
        #expect(runtime.phase == .idle && runtime.resident == nil)
    }

    @Test func aReplacementWaitsUntilTheOldReplyHasDrained() async throws {
        let started = Latch(), drain = Latch()
        let engine = FakeLocalEngine { _, _ in
            started.open()
            await drain.wait()
            try Task.checkCancellation()
            return LocalTurnOutcome(finish: .complete)
        }
        let runtime = LocalRuntimeCoordinator { _ in engine }
        let first = Task { try await run(runtime) }
        await started.wait()
        first.cancel()
        runtime.noteCancellation()
        #expect(runtime.phase == .draining)
        engine.setGenerate(FakeLocalEngine.reply("ok"))
        let second = Task { try await run(runtime) }
        let unload = Task { await runtime.unload() }
        try await Task.sleep(for: .milliseconds(100))
        #expect(engine.requests.count == 1 && !engine.calls.contains("unload"))
        drain.open()
        await #expect(throws: CancellationError.self) { _ = try await first.value }
        _ = try await second.value
        await unload.value
        #expect(engine.mostRunning == 1)
    }

    @Test func stoppingDuringLoadNeverGenerates() async throws {
        let loading = Latch(), finish = Latch()
        let engine = FakeLocalEngine()
        engine.setLoad { loading.open(); await finish.wait() }
        let runtime = LocalRuntimeCoordinator { _ in engine }
        let task = Task { try await run(runtime) }
        await loading.wait()
        #expect(runtime.phase == .loading)
        task.cancel()
        runtime.noteCancellation()
        finish.open()
        await #expect(throws: CancellationError.self) { _ = try await task.value }
        #expect(engine.requests.isEmpty && !runtime.isBusy)
        _ = try await run(runtime)
        #expect(engine.requests.count == 1)
    }

    @Test func aFailedLoadRecovers() async throws {
        let engine = FakeLocalEngine()
        engine.setLoad { throw LocalModelError.incompatible("no") }
        let runtime = LocalRuntimeCoordinator { _ in engine }
        await #expect(throws: LocalModelError.incompatible("no")) { _ = try await run(runtime) }
        #expect(runtime.phase == .idle && runtime.resident == nil)
        engine.setLoad {}
        _ = try await run(runtime)
        #expect(runtime.phase == .ready)
    }

    @Test func anUnsafeLoadIsRefusedBeforeTheEngineSeesIt() async {
        let engine = FakeLocalEngine()
        let runtime = LocalRuntimeCoordinator { _ in engine }
        await #expect(throws: LocalModelError.notEnoughMemory) {
            _ = try await run(runtime, signals: { LocalResourceSignals(headroomBytes: 10) })
        }
        await #expect(throws: LocalModelError.self) {
            _ = try await run(runtime, signals: { LocalResourceSignals(thermal: .serious, headroomBytes: 1_000_000) })
        }
        #expect(engine.calls.allSatisfy { $0 == "unload" })
    }

    @Test func heatThatStartsDuringALoadPreventsGeneration() async {
        let engine = FakeLocalEngine()
        let runtime = LocalRuntimeCoordinator { _ in engine }
        var signals = LocalResourceSignals(headroomBytes: 1_000_000)
        engine.setLoad { await MainActor.run { signals.thermal = .critical } }
        await #expect(throws: LocalModelError.self) { _ = try await run(runtime, signals: { signals }) }
        #expect(engine.requests.isEmpty)
        #expect(await waitUntil { runtime.resident == nil }, "hot weights are not kept")
    }

    @Test func lowPowerFreesTheWeightsRightAfterTheReply() async throws {
        let engine = FakeLocalEngine()
        let runtime = LocalRuntimeCoordinator { _ in engine }
        _ = try await run(runtime, signals: { LocalResourceSignals(lowPower: true, headroomBytes: 1_000_000) })
        #expect(engine.requests.first?.limits.replyTokens == 256)
        #expect(await waitUntil { runtime.phase == .idle })
        #expect(engine.calls.last == "unload")
    }

    @Test func aClosedGateHoldsWorkUntilItOpensOrIsCancelled() async throws {
        let gate = LocalComputeGate()
        gate.set(open: false)
        let held = Task { try await gate.pass() }
        try await Task.sleep(for: .milliseconds(60))
        held.cancel()
        await #expect(throws: CancellationError.self) { try await held.value }
        let released = Task { try await gate.pass() }
        gate.set(open: true)
        try await released.value
    }
}
