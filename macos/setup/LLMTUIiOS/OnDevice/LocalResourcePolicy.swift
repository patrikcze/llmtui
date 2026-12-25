import Foundation
import UIKit
import os

/// The device conditions the on-device policy looks at.
nonisolated struct LocalResourceSignals: Equatable, Sendable {
    var thermal: ProcessInfo.ThermalState = .nominal
    var lowPower = false
    var isForeground = true
    /// Bytes this process may still allocate. Nil when iOS does not say;
    /// that is treated as limited, never as unlimited.
    var headroomBytes: Int?
}

/// What the app may do with on-device models right now.
nonisolated struct LocalResourceDecision: Equatable, Sendable {
    /// Why nothing may load or generate, and anything running must stop.
    var blocked: LocalReplyEnd?
    var limits: LocalTurnLimits
    var idleUnload: Duration
    /// Whether queued messages may start on their own.
    var drainsQueue: Bool
    /// Whether gigabytes of hashing may run.
    var allowsVerification: Bool

    var blockedMessage: String {
        switch blocked {
        case .heat?: "The device is too warm for on-device models. Let it cool down, then try again. Your message is kept."
        case .background?: "On-device replies only run while the app is open."
        default: "On-device models are paused."
        }
    }
}

/// The resource rules, as a pure function so tests can inject every
/// condition. The numbers are starting values to be tuned with device
/// measurements, not iOS limits. Simultaneous conditions combine to the
/// most restrictive result.
nonisolated enum LocalResourcePolicy {
    static let contextTokens = 4_096
    static let replyTokens = 512
    static let reducedReplyTokens = 256
    static let unknownHeadroomContextTokens = 2_048
    static let prefillBatch = 256
    static let reducedPrefillBatch = 64
    static let idleUnload = Duration.seconds(30)

    static func decide(_ signals: LocalResourceSignals) -> LocalResourceDecision {
        var decision = LocalResourceDecision(
            blocked: nil,
            limits: LocalTurnLimits(contextTokens: contextTokens, replyTokens: replyTokens, prefillBatch: prefillBatch),
            idleUnload: idleUnload, drainsQueue: true, allowsVerification: true
        )
        if signals.lowPower || signals.thermal != .nominal {
            decision.limits.replyTokens = reducedReplyTokens
            decision.limits.prefillBatch = reducedPrefillBatch
            decision.idleUnload = .zero
            decision.drainsQueue = false
        }
        if signals.thermal == .serious || signals.thermal == .critical {
            decision.blocked = .heat
            decision.allowsVerification = false
        }
        if !signals.isForeground {
            decision.blocked = decision.blocked ?? .background
            decision.idleUnload = .zero
            decision.drainsQueue = false
            decision.allowsVerification = false
        }
        return decision
    }

    /// Whether a downloaded model may be loaded, and with how much context.
    /// `requiredHeadroom` is the catalog's conservative, uncalibrated
    /// allowance until device measurements replace it.
    static func admitLoad(requiredHeadroom: Int, signals: LocalResourceSignals, limits: LocalTurnLimits) throws -> LocalTurnLimits {
        guard let headroom = signals.headroomBytes else {
            var reduced = limits
            reduced.contextTokens = min(reduced.contextTokens, unknownHeadroomContextTokens)
            reduced.replyTokens = min(reduced.replyTokens, reducedReplyTokens)
            return reduced
        }
        guard headroom >= requiredHeadroom else { throw LocalModelError.notEnoughMemory }
        return limits
    }
}

/// Watches heat, Low Power Mode and memory warnings through notifications.
/// Nothing is observed until the first on-device model is chosen, so a
/// server-only user pays nothing, and nothing is polled.
@MainActor
final class LocalResourceMonitor {
    private(set) var signals = LocalResourceSignals()
    var onChange: () -> Void = {}
    var onMemoryWarning: () -> Void = {}
    /// Tests inject signals and turn the real ones off.
    private let usesSystem: Bool
    private var observers: [NSObjectProtocol] = []

    init(usesSystem: Bool = true) { self.usesSystem = usesSystem }

    func start() {
        guard usesSystem, observers.isEmpty else { return }
        refresh()
        let center = NotificationCenter.default
        for name in [ProcessInfo.thermalStateDidChangeNotification, Notification.Name.NSProcessInfoPowerStateDidChange] {
            observers.append(center.addObserver(forName: name, object: nil, queue: .main) { [weak self] _ in
                MainActor.assumeIsolated {
                    self?.refresh()
                    self?.onChange()
                }
            })
        }
        observers.append(center.addObserver(forName: UIApplication.didReceiveMemoryWarningNotification, object: nil, queue: .main) { [weak self] _ in
            MainActor.assumeIsolated { self?.onMemoryWarning() }
        })
    }

    /// Reads the current conditions, right before a decision needs them.
    @discardableResult
    func refresh() -> LocalResourceSignals {
        guard usesSystem else { return signals }
        signals.thermal = ProcessInfo.processInfo.thermalState
        signals.lowPower = ProcessInfo.processInfo.isLowPowerModeEnabled
        #if targetEnvironment(simulator)
        signals.headroomBytes = nil
        #else
        let available = os_proc_available_memory()
        signals.headroomBytes = available > 0 ? available : nil
        #endif
        return signals
    }

    func setForeground(_ value: Bool) {
        guard signals.isForeground != value else { return }
        signals.isForeground = value
        onChange()
    }

    /// Injects conditions, for tests and simulated dangerous states.
    func simulate(_ change: (inout LocalResourceSignals) -> Void) {
        change(&signals)
        onChange()
    }

    func simulateMemoryWarning() { onMemoryWarning() }
}

/// Holds GPU work back while the app is inactive. iOS refuses GPU work from
/// a backgrounded app, and `.inactive` always comes before `.background`,
/// so an engine that checks this before each step has nothing in flight by
/// then.
nonisolated final class LocalComputeGate: Sendable {
    private let open = OSAllocatedUnfairLock(initialState: true)

    var isOpen: Bool { open.withLock { $0 } }
    func set(open value: Bool) { open.withLock { $0 = value } }

    func pass() async throws {
        while !isOpen { try await Task.sleep(for: .milliseconds(30)) }
        try Task.checkCancellation()
    }
}
