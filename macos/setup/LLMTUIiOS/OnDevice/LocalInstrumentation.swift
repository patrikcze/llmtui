import Foundation
import os

/// Signposts and timings for on-device replies. Only durations, counts and
/// model IDs are recorded: never a prompt, a reply or a file path.
nonisolated enum LocalSignposts {
    static let signposter = OSSignposter(subsystem: "com.patriknakladalpersonalteam.LLMTUIiOS", category: "on-device")
}

/// The timings of one on-device reply, for the opt-in performance suite.
/// Nil means it did not happen or was not measured.
nonisolated struct LocalTurnMetrics: Codable, Equatable, Sendable {
    var backend: String
    var modelID: String
    var admission: Double?
    var load: Double?
    var firstText: Double?
    var lastText: Double?
    var stopToDrained: Double?
    var total: Double?
    var promptTokens: Int?
    var replyTokens: Int?
    var peakFootprintBytes: Int?
}

nonisolated enum LocalMemory {
    /// The process footprint iOS charges against its memory limit.
    static func footprint() -> Int? {
        var info = task_vm_info_data_t()
        var count = mach_msg_type_number_t(MemoryLayout<task_vm_info_data_t>.size / MemoryLayout<integer_t>.size)
        let result = withUnsafeMutablePointer(to: &info) { pointer in
            pointer.withMemoryRebound(to: integer_t.self, capacity: Int(count)) {
                task_info(mach_task_self_, task_flavor_t(TASK_VM_INFO), $0, &count)
            }
        }
        return result == KERN_SUCCESS ? Int(info.phys_footprint) : nil
    }
}
