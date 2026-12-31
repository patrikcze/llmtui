import Foundation

/// Collects one output stream of a running process.
///
/// The system calls a file handle's reader one at a time, so appending in the
/// reader itself keeps the bytes in order. Reading continues to the end of
/// the stream even after the limit, because a full pipe would block the
/// command.
nonisolated final class CommandOutput: @unchecked Sendable {
    static let limit = 65_536

    private let handle: FileHandle
    private let lock = NSLock()
    private var data = Data()
    private var truncated = false
    private var ended = false

    init(_ pipe: Pipe) {
        handle = pipe.fileHandleForReading
        handle.readabilityHandler = { [weak self] handle in
            let chunk = handle.availableData
            guard let self else { return }
            if chunk.isEmpty { handle.readabilityHandler = nil }
            self.append(chunk)
        }
    }

    private func append(_ chunk: Data) {
        lock.withLock {
            if chunk.isEmpty { ended = true; return }
            let room = max(0, Self.limit - data.count)
            data.append(chunk.prefix(room))
            if chunk.count > room { truncated = true }
        }
    }

    /// Waits for the end of the stream, but no longer than `deadline`: a
    /// process the command left running can hold the pipe open.
    func waitForEnd(until deadline: Date) async {
        while !lock.withLock({ ended }), Date() < deadline {
            do { try await Task.sleep(for: .milliseconds(5)) } catch { return }
        }
    }

    func stop() { handle.readabilityHandler = nil }

    var text: String {
        lock.withLock {
            guard truncated else { return String(decoding: data, as: UTF8.self) }
            return String(decoding: data.droppingPartialCharacter(), as: UTF8.self) + "\n[output truncated]"
        }
    }
}
