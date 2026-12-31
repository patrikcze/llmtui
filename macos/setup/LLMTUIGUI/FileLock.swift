import Darwin
import Foundation

/// The lock the Go app takes in `internal/filelock`: an advisory flock(2) on
/// a permanent "<path>.lock" file, held while a shared file is read, changed
/// and replaced. The system releases it when the holder exits, and the lock
/// file is never deleted.
nonisolated enum FileLock {
    struct Timeout: Error {}

    static func withLock<T>(_ path: String, timeout: TimeInterval, _ body: () throws -> T) throws -> T {
        let descriptor = open(path + ".lock", O_CREAT | O_RDWR | O_CLOEXEC, 0o600)
        guard descriptor >= 0 else { throw CocoaError(.fileWriteUnknown) }
        defer { close(descriptor) }
        let deadline = Date().addingTimeInterval(timeout)
        while flock(descriptor, LOCK_EX | LOCK_NB) != 0 {
            guard errno == EWOULDBLOCK || errno == EINTR else { throw CocoaError(.fileWriteUnknown) }
            guard Date() < deadline else { throw Timeout() }
            usleep(5_000)
        }
        defer { flock(descriptor, LOCK_UN) }
        return try body()
    }
}
