import Foundation

/// Copies a model the user picked in Files into staging. Only the catalog's
/// own file names are read; everything then goes through the same size and
/// hash checks as a download.
nonisolated enum LocalModelImporter {
    /// The catalog entry a picked file or folder could be, by the expected
    /// names and sizes. The hashes decide later.
    static func match(_ source: URL, in entries: [LocalCatalogEntry]) throws -> LocalCatalogEntry {
        var info = stat()
        guard lstat(source.path, &info) == 0 else { throw LocalInstallError.missingFile(source.lastPathComponent) }
        switch info.st_mode & S_IFMT {
        case S_IFLNK: throw LocalInstallError.unsafeSource(source.lastPathComponent)
        case S_IFDIR:
            // With several models, name the problem of the one this folder
            // is: the one whose weights file has the right size.
            var problem: (any Error)?
            for entry in entries {
                do {
                    for file in entry.files { _ = try sourceFile(file, in: source) }
                    return entry
                } catch {
                    let isThisModel = entry.weights.map { (try? sourceFile($0, in: source)) != nil } ?? false
                    if isThisModel || problem == nil { problem = error }
                    if isThisModel { break }
                }
            }
            throw problem ?? LocalInstallError.unrecognized
        case S_IFREG:
            // A single file can only be a one-file entry (a GGUF).
            guard let entry = entries.first(where: { $0.files.count == 1 && $0.files[0].bytes == Int(info.st_size) }) else {
                throw LocalInstallError.unrecognized
            }
            return entry
        default: throw LocalInstallError.unsafeSource(source.lastPathComponent)
        }
    }

    private static func sourceFile(_ file: LocalCatalogEntry.File, in folder: URL) throws -> URL {
        let url = folder.appending(path: file.path, directoryHint: .notDirectory)
        var info = stat()
        guard lstat(url.path, &info) == 0 else { throw LocalInstallError.missingFile(file.path) }
        guard info.st_mode & S_IFMT == S_IFREG else { throw LocalInstallError.unsafeSource(file.path) }
        // The name is one component, so this only fails if the folder
        // itself resolves somewhere else.
        guard url.resolvingSymlinksInPath().deletingLastPathComponent() == folder.resolvingSymlinksInPath() else {
            throw LocalInstallError.unsafeSource(file.path)
        }
        guard Int(info.st_size) == file.bytes else { throw LocalInstallError.wrongSize(file.path) }
        return url
    }

    /// Copies the entry's files into staging. Coordinated, so a file still
    /// in iCloud is fetched first and nothing changes it while it is read.
    @concurrent
    static func stage(_ source: URL, as entry: LocalCatalogEntry, store: LocalModelStore, progress: @Sendable (Int) -> Void) async throws {
        try store.prepareStaging(entry)
        var coordinationError: NSError?
        var failure: (any Error)?
        NSFileCoordinator().coordinate(readingItemAt: source, options: .withoutChanges, error: &coordinationError) { granted in
            do {
                var info = stat()
                guard lstat(granted.path, &info) == 0 else { throw LocalInstallError.missingFile(source.lastPathComponent) }
                let isFolder = info.st_mode & S_IFMT == S_IFDIR
                for file in entry.files {
                    let from = isFolder ? try sourceFile(file, in: granted) : granted
                    try copy(from, to: store.stagedFile(file, of: entry), expected: file, progress: progress)
                }
            } catch { failure = error }
        }
        if let failure { throw failure }
        if let coordinationError { throw coordinationError }
    }

    private static func copy(_ source: URL, to destination: URL, expected file: LocalCatalogEntry.File, progress: (Int) -> Void) throws {
        let descriptor = open(source.path, O_RDONLY | O_NOFOLLOW)
        guard descriptor >= 0 else { throw LocalInstallError.unsafeSource(file.path) }
        let input = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
        // Written under a temporary name, so a partial copy is never taken
        // for a complete staged file.
        let partial = destination.deletingLastPathComponent().appending(path: ".\(file.path).partial")
        try? FileManager.default.removeItem(at: partial)
        guard FileManager.default.createFile(atPath: partial.path, contents: nil, attributes: [.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication]) else {
            throw LocalInstallError.missingFile(file.path)
        }
        do {
            let output = try FileHandle(forWritingTo: partial)
            defer { try? output.close() }
            var total = 0
            while true {
                try Task.checkCancellation()
                let count = try autoreleasepool { () -> Int in
                    guard let chunk = try input.read(upToCount: 1 << 20) else { return 0 }
                    try output.write(contentsOf: chunk)
                    return chunk.count
                }
                if count == 0 { break }
                total += count
                guard total <= file.bytes else { throw LocalInstallError.tooLarge(file.path) }
                progress(count)
            }
            guard total == file.bytes else { throw LocalInstallError.wrongSize(file.path) }
        } catch {
            try? FileManager.default.removeItem(at: partial)
            throw error
        }
        try? FileManager.default.removeItem(at: destination)
        try FileManager.default.moveItem(at: partial, to: destination)
    }
}
