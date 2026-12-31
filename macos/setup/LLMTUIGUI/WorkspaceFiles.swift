import Darwin
import Foundation

/// Opens files and folders for the workspace tools so that the check and the
/// use concern the same object: the path is checked on the open descriptor,
/// not on a name that may point elsewhere a moment later.
nonisolated enum WorkspaceFiles {
    /// The real location of `path`, with every link followed, or nil when it
    /// does not exist.
    static func realPath(_ path: String) -> String? {
        guard let resolved = realpath(path, nil) else { return nil }
        defer { free(resolved) }
        return String(cString: resolved)
    }

    static func contains(_ path: String, in root: String) -> Bool {
        path == root || path.hasPrefix(root.hasSuffix("/") ? root : root + "/")
    }

    /// The contents of a regular file that really lies below `root` (itself a
    /// real path), or nil. Links that stay inside are followed; pipes and
    /// devices are never read.
    static func read(_ path: String, below root: String) -> Data? {
        let descriptor = open(path, O_RDONLY | O_NONBLOCK | O_CLOEXEC)
        guard descriptor >= 0 else { return nil }
        let handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
        var info = stat()
        guard fstat(descriptor, &info) == 0, info.st_mode & S_IFMT == S_IFREG,
              let location = location(of: descriptor), contains(location, in: root) else { return nil }
        return try? handle.readToEnd() ?? Data()
    }

    /// The real location a new or existing item at `path` would have. The
    /// deepest folder that exists decides; a link that leads nowhere cannot be
    /// judged and is refused.
    static func destination(for path: String) -> String? {
        var existing = path
        var missing: [String] = []
        while true {
            if let real = realPath(existing) {
                return missing.reversed().reduce(real) { ($0 as NSString).appendingPathComponent($1) }
            }
            var info = stat()
            guard lstat(existing, &info) != 0, existing != "/", !existing.isEmpty else { return nil }
            missing.append((existing as NSString).lastPathComponent)
            existing = (existing as NSString).deletingLastPathComponent
        }
    }

    /// Creates the missing folders of `directory`, a path `destination`
    /// returned, without following a link that appeared since.
    static func createDirectories(_ directory: String, below root: String) throws {
        guard contains(directory, in: root) else { throw ToolRuntimeError.outsideWorkspace }
        var current = open(root, O_RDONLY | O_DIRECTORY | O_CLOEXEC)
        guard current >= 0 else { throw CocoaError(.fileNoSuchFile) }
        defer { close(current) }
        for component in directory.dropFirst(root.count).split(separator: "/").map(String.init) {
            if mkdirat(current, component, 0o755) != 0, errno != EEXIST { throw CocoaError(.fileWriteUnknown) }
            let next = openat(current, component, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
            guard next >= 0 else { throw ToolRuntimeError.symlinkEscape }
            close(current)
            current = next
        }
    }

    private static func location(of descriptor: Int32) -> String? {
        var buffer = [CChar](repeating: 0, count: Int(MAXPATHLEN))
        guard fcntl(descriptor, F_GETPATH, &buffer) == 0 else { return nil }
        return String(cString: buffer)
    }
}
