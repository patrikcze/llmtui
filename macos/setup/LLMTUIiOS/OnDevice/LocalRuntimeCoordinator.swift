import Foundation
import Observation
import os

/// A verified model directory handed to an engine.
nonisolated struct LocalEngineModel: Equatable, Sendable {
    let binding: LocalModelBinding
    let directory: URL
    let entry: LocalCatalogEntry
}

/// One inference engine. All native work happens inside these calls and off
/// the main actor, and each call returns only when its native work has
/// finished, so the coordinator can free or replace weights safely.
nonisolated protocol LocalEngine: AnyObject, Sendable {
    /// Loads a downloaded model. Apple's engine has nothing to load.
    func load(_ model: LocalEngineModel) async throws
    /// Generates one reply. Throws `CancellationError` once cancelled work
    /// has drained. Keeps no state between calls.
    func generate(
        _ request: LocalTurnRequest, gate: LocalComputeGate,
        emit: @escaping @Sendable (LocalEvent) async -> Void
    ) async throws -> LocalTurnOutcome
    func unload() async
}

/// Owns the app's only on-device execution lease and the only resident
/// downloaded model. Every step rechecks the lease after a suspension, so a
/// cancelled or replaced reply can never load, generate or free anything.
@MainActor
@Observable
final class LocalRuntimeCoordinator {
    enum Phase: String, Sendable {
        case idle, loading, ready, generating, draining
    }

    private(set) var phase: Phase = .idle
    /// The downloaded model whose weights are in memory.
    private(set) var resident: LocalModelBinding?
    /// The model a reply is running on.
    private(set) var inUse: LocalModelBinding?
    private(set) var lastMetrics: LocalTurnMetrics?

    let gate = LocalComputeGate()
    @ObservationIgnored private let makeEngine: (LocalBackend) -> (any LocalEngine)?
    @ObservationIgnored private var engine: (any LocalEngine)?
    @ObservationIgnored private var lease: UUID?
    @ObservationIgnored private var idleTask: Task<Void, Never>?
    @ObservationIgnored private var idleWaiters: [CheckedContinuation<Void, Never>] = []
    @ObservationIgnored private var cancelRequestedAt: ContinuousClock.Instant?

    init(makeEngine: @escaping (LocalBackend) -> (any LocalEngine)?) {
        self.makeEngine = makeEngine
    }

    var isBusy: Bool { lease != nil }

    /// Runs one reply. `decide` is asked again after every suspension that
    /// could outlive the conditions it was admitted under; `model` opens the
    /// verified files and is called only when the weights are not resident.
    func run(
        _ request: LocalTurnRequest,
        decide: () -> LocalResourceDecision,
        requiredHeadroom: Int?,
        signals: () -> LocalResourceSignals,
        model: () async throws -> LocalEngineModel?,
        emit: @escaping @Sendable (LocalEvent) async -> Void
    ) async throws -> LocalTurnOutcome {
        // Weights that are being freed hold the lease too; wait them out
        // rather than load a second model beside them.
        while lease != nil {
            await waitUntilDrained()
            try Task.checkCancellation()
        }
        let id = request.generationID
        lease = id
        inUse = request.binding
        cancelRequestedAt = nil
        idleTask?.cancel()
        idleTask = nil
        let clock = ContinuousClock()
        let started = clock.now
        var metrics = LocalTurnMetrics(backend: request.binding.backend.rawValue, modelID: request.binding.modelID)
        let timing = LocalFirstTextClock()
        let signpost = LocalSignposts.signposter.beginInterval("Reply")
        do {
            try admit(decide())
            var request = request
            request.limits = decide().limits
            metrics.admission = Self.seconds(clock.now - started)

            if engine == nil || engineBackend != request.binding.backend || (resident != nil && resident != request.binding) {
                await releaseEngine()
                try check(id)
                try admit(decide())
                guard let made = makeEngine(request.binding.backend) else {
                    throw LocalModelError.engineUnavailable("\(request.binding.displayName) cannot run in this version of the app.")
                }
                engine = made
                engineBackend = request.binding.backend
            }
            if let requiredHeadroom {
                if resident == nil {
                    request.limits = try LocalResourcePolicy.admitLoad(requiredHeadroom: requiredHeadroom, signals: signals(), limits: request.limits)
                } else if signals().headroomBytes == nil {
                    request.limits = try LocalResourcePolicy.admitLoad(requiredHeadroom: 0, signals: signals(), limits: request.limits)
                }
            }
            if resident != request.binding, request.binding.backend != .apple {
                phase = .loading
                let loadStarted = clock.now
                let loading = LocalSignposts.signposter.beginInterval("Load weights")
                defer { LocalSignposts.signposter.endInterval("Load weights", loading) }
                guard let model = try await model() else { throw LocalModelError.notInstalled(request.binding.displayName) }
                try check(id)
                try admit(decide())
                try await engine?.load(model)
                // Recorded before the check: the weights are in memory now
                // whatever happened to this reply meanwhile.
                resident = request.binding
                metrics.load = Self.seconds(clock.now - loadStarted)
                try check(id)
                try admit(decide())
            }
            phase = .generating
            guard let engine else { throw LocalModelError.busy }
            let outcome = try await engine.generate(request, gate: gate) { event in
                timing.mark()
                await emit(event)
            }
            try check(id)
            metrics.promptTokens = outcome.usage.promptTokens
            metrics.replyTokens = outcome.usage.replyTokens
            finish(id, metrics: metrics, timing: timing, started: started, signpost: signpost, idle: decide().idleUnload)
            return outcome
        } catch {
            // A failed load leaves nothing usable behind.
            if phase == .loading, resident != request.binding { await releaseEngine() }
            finish(id, metrics: metrics, timing: timing, started: started, signpost: signpost, idle: decide().idleUnload)
            if Task.isCancelled { throw CancellationError() }
            throw error
        }
    }

    /// Called the moment a reply is cancelled, before its native work has
    /// finished, so the UI and later requests see it draining.
    func noteCancellation() {
        guard lease != nil, cancelRequestedAt == nil else { return }
        cancelRequestedAt = .now
        phase = .draining
        LocalSignposts.signposter.emitEvent("Stop requested")
    }

    /// Frees the weights now, or as soon as the running reply has drained.
    /// Does not cancel that reply: the caller does.
    func unload() async {
        while lease != nil { await waitUntilDrained() }
        await releaseHoldingLease()
    }

    /// Returns when no reply holds the lease.
    func waitUntilDrained() async {
        while lease != nil {
            await withCheckedContinuation { idleWaiters.append($0) }
        }
    }

    // MARK: - Steps

    @ObservationIgnored private var engineBackend: LocalBackend?

    private func check(_ id: UUID) throws {
        try Task.checkCancellation()
        guard lease == id else { throw CancellationError() }
    }

    private func admit(_ decision: LocalResourceDecision) throws {
        if let blocked = decision.blocked { throw LocalModelError.paused(blocked, decision.blockedMessage) }
    }

    private func releaseEngine() async {
        guard let old = engine else { return }
        engine = nil
        engineBackend = nil
        // Not `resident = nil` yet: the weights are in memory until this returns.
        await old.unload()
        resident = nil
        if lease == nil { phase = .idle }
    }

    private func finish(_ id: UUID, metrics: LocalTurnMetrics, timing: LocalFirstTextClock, started: ContinuousClock.Instant, signpost: OSSignpostIntervalState, idle: Duration) {
        var metrics = metrics
        let now = ContinuousClock.now
        metrics.total = Self.seconds(now - started)
        metrics.firstText = timing.first.map { Self.seconds($0 - started) }
        metrics.lastText = timing.last.map { Self.seconds($0 - started) }
        metrics.stopToDrained = cancelRequestedAt.map { Self.seconds(now - $0) }
        metrics.peakFootprintBytes = LocalMemory.footprint()
        lastMetrics = metrics
        LocalSignposts.signposter.endInterval("Reply", signpost)
        guard lease == id else { return }
        lease = nil
        inUse = nil
        cancelRequestedAt = nil
        phase = resident == nil ? .idle : .ready
        wakeWaiters()
        if resident != nil { scheduleUnload(after: idle) }
    }

    private func wakeWaiters() {
        let waiters = idleWaiters
        idleWaiters = []
        waiters.forEach { $0.resume() }
    }

    /// Frees the weights while holding the lease, so a reply sent meanwhile
    /// waits instead of loading beside weights that are going away.
    private func releaseHoldingLease() async {
        idleTask?.cancel()
        idleTask = nil
        guard engine != nil else { return }
        let id = UUID()
        lease = id
        phase = .draining
        let signpost = LocalSignposts.signposter.beginInterval("Unload")
        await releaseEngine()
        LocalSignposts.signposter.endInterval("Unload", signpost)
        lease = nil
        phase = .idle
        wakeWaiters()
    }

    private func scheduleUnload(after delay: Duration) {
        idleTask?.cancel()
        idleTask = Task { [weak self] in
            if delay > .zero { try? await Task.sleep(for: delay) }
            guard !Task.isCancelled, let self, self.lease == nil else { return }
            await self.releaseHoldingLease()
        }
    }

    private static func seconds(_ duration: Duration) -> Double {
        Double(duration.components.seconds) + Double(duration.components.attoseconds) / 1e18
    }
}

/// When the first and last text of a reply arrived.
nonisolated final class LocalFirstTextClock: Sendable {
    private let times = OSAllocatedUnfairLock<(first: ContinuousClock.Instant?, last: ContinuousClock.Instant?)>(initialState: (nil, nil))
    var first: ContinuousClock.Instant? { times.withLock { $0.first } }
    var last: ContinuousClock.Instant? { times.withLock { $0.last } }
    func mark() {
        let now = ContinuousClock.now
        times.withLock {
            if $0.first == nil { $0.first = now }
            $0.last = now
        }
    }
}
