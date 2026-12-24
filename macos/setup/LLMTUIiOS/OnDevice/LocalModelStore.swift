import CryptoKit
import Foundation

/// Installed and partly downloaded model files, under Application Support
/// and apart from chats and attachments:
///
///     LocalModels/installed/<entry>/   verified files plus receipt.json
///     LocalModels/staging/<entry>/     downloads and imports in progress
///     LocalModels/trash/               deletions being removed
///
/// A folder reaches `installed` only by one rename, after every file has
/// been verified and the receipt written into it, so there is no separate
/// registry that could disagree with the files after a crash.
nonisolated struct LocalModelStore: Sendable {
    struct Receipt: Codable, Equatable, Sendable {
        struct File: Codable, Equatable, Sendable {
            let path: String
            let bytes: Int
            let sha256: String
            var modified: Date
        }
        let entryID: String
        let revision: String
        var files: [File]
    }

    enum Condition: Equatable, Sendable {
        case missing
        case installed
        /// Same sizes but changed dates: hash again before use.
        case suspect
        case damaged
        case locked
    }

    let root: URL

    /// Where iOS keeps the partial file of a running or paused download.
    let temporary: URL

    /// A store with its own root (tests) never touches the app's real
    /// temporary folder.
    init(root: URL? = nil, temporary: URL? = nil) {
        self.root = root ?? URL.applicationSupportDirectory.appending(path: "LocalModels", directoryHint: .isDirectory)
        self.temporary = temporary ?? root?.appending(path: "tmp", directoryHint: .isDirectory) ?? FileManager.default.temporaryDirectory
    }

    private var installed: URL { root.appending(path: "installed", directoryHint: .isDirectory) }
    private var staging: URL { root.appending(path: "staging", directoryHint: .isDirectory) }
    private var trash: URL { root.appending(path: "trash", directoryHint: .isDirectory) }
    private static let receiptName = "receipt.json"

    func installedDirectory(_ entry: LocalCatalogEntry) -> URL {
        installed.appending(path: entry.directoryName, directoryHint: .isDirectory)
    }

    func stagingDirectory(_ entry: LocalCatalogEntry) -> URL {
        staging.appending(path: entry.directoryName, directoryHint: .isDirectory)
    }

    func stagedFile(_ file: LocalCatalogEntry.File, of entry: LocalCatalogEntry) -> URL {
        stagingDirectory(entry).appending(path: file.path, directoryHint: .notDirectory)
    }

    func resumeFile(_ file: LocalCatalogEntry.File, of entry: LocalCatalogEntry) -> URL {
        stagingDirectory(entry).appending(path: ".\(file.path).resume", directoryHint: .notDirectory)
    }

    /// Whether anything was ever stored. False means launch does no work.
    var exists: Bool { FileManager.default.fileExists(atPath: root.path) }

    /// Creates the folders, excluded from backup and readable after the
    /// first unlock (a download may finish while the phone is locked).
    func prepareStaging(_ entry: LocalCatalogEntry) throws {
        let manager = FileManager.default
        let attributes: [FileAttributeKey: Any] = [.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication]
        for url in [root, installed, staging, stagingDirectory(entry)] {
            try manager.createDirectory(at: url, withIntermediateDirectories: true, attributes: attributes)
        }
        var values = URLResourceValues()
        values.isExcludedFromBackup = true
        var folder = root
        try folder.setResourceValues(values)
    }

    func freeBytes() -> Int? {
        var url = root
        while !FileManager.default.fileExists(atPath: url.path), url.path != "/" { url.deleteLastPathComponent() }
        return (try? url.resourceValues(forKeys: [.volumeAvailableCapacityForImportantUsageKey]))?
            .volumeAvailableCapacityForImportantUsage.map(Int.init)
    }

    /// Bytes of `entry` already staged in complete files.
    func stagedBytes(_ entry: LocalCatalogEntry) -> Int {
        entry.files.reduce(0) { $0 + (Self.regularSize(stagedFile($1, of: entry)) == $1.bytes ? $1.bytes : 0) }
    }

    func hasStaging(_ entry: LocalCatalogEntry) -> Bool {
        FileManager.default.fileExists(atPath: stagingDirectory(entry).path)
    }

    // MARK: - Checks

    /// The size of a regular file, or nil for anything else, a symlink
    /// included: `lstat` does not follow it.
    static func regularSize(_ url: URL) -> Int? {
        var info = stat()
        guard lstat(url.path, &info) == 0, info.st_mode & S_IFMT == S_IFREG else { return nil }
        return Int(info.st_size)
    }

    private static func modified(_ url: URL) -> Date? {
        var info = stat()
        guard lstat(url.path, &info) == 0 else { return nil }
        return Date(timeIntervalSince1970: Double(info.st_mtimespec.tv_sec) + Double(info.st_mtimespec.tv_nsec) / 1e9)
    }

    /// A cheap check of the installed files against the receipt: presence,
    /// type, size and date. No hashing.
    func condition(of entry: LocalCatalogEntry) -> Condition {
        let directory = installedDirectory(entry)
        guard FileManager.default.fileExists(atPath: directory.path) else { return .missing }
        let receipt: Receipt
        do {
            receipt = try JSONDecoder().decode(Receipt.self, from: Data(contentsOf: directory.appending(path: Self.receiptName)))
        } catch let error as CocoaError where error.code == .fileReadNoPermission {
            return .locked
        } catch {
            return .damaged
        }
        guard receipt.entryID == entry.id, receipt.revision == entry.revision else { return .damaged }
        var suspect = false
        for file in entry.files {
            guard let recorded = receipt.files.first(where: { $0.path == file.path }),
                  recorded.sha256 == file.sha256, recorded.bytes == file.bytes else { return .damaged }
            let url = directory.appending(path: file.path)
            guard Self.regularSize(url) == file.bytes else { return .damaged }
            if let date = Self.modified(url), abs(date.timeIntervalSince(recorded.modified)) > 0.001 { suspect = true }
        }
        return suspect ? .suspect : .installed
    }

    /// Hashes a file in 1 MB reads, so gigabytes never sit in memory, and
    /// checks for cancellation between reads. Runs off the main actor.
    @concurrent
    static func verify(_ url: URL, expected file: LocalCatalogEntry.File, progress: @Sendable (Int) -> Void = { _ in }) async throws {
        guard let size = regularSize(url) else { throw LocalInstallError.missingFile(file.path) }
        guard size == file.bytes else { throw LocalInstallError.wrongSize(file.path) }
        let digest = try hash(url, limit: file.bytes, progress: progress)
        guard digest == file.sha256 else { throw LocalInstallError.wrongHash(file.path) }
    }

    static func hash(_ url: URL, limit: Int, progress: (Int) -> Void = { _ in }) throws -> String {
        let descriptor = open(url.path, O_RDONLY | O_NOFOLLOW)
        guard descriptor >= 0 else { throw errno == EPERM || errno == EACCES ? LocalInstallError.locked : LocalInstallError.missingFile(url.lastPathComponent) }
        let handle = FileHandle(fileDescriptor: descriptor, closeOnDealloc: true)
        var hasher = SHA256()
        var total = 0
        while true {
            try Task.checkCancellation()
            let count = try autoreleasepool { () -> Int in
                guard let chunk = try handle.read(upToCount: 1 << 20) else { return 0 }
                hasher.update(data: chunk)
                return chunk.count
            }
            if count == 0 { break }
            total += count
            guard total <= limit else { throw LocalInstallError.wrongSize(url.lastPathComponent) }
            progress(count)
        }
        return hasher.finalize().map { String(format: "%02x", $0) }.joined()
    }

    /// Checks what the files say about themselves. The hashes already pin
    /// every byte; this catches a catalog entry that describes the wrong
    /// pack before a runtime sees it.
    func validateContents(of entry: LocalCatalogEntry, in directory: URL) throws {
        switch entry.backend {
        case .mlx:
            var needed = ["config.json", "tokenizer.json", "tokenizer_config.json", "chat_template.jinja"]
            // Only Bonsai has this one, and without it answers wrongly.
            if entry.modelType == "prism_hadamard_qwen35" { needed.append("hadamard.json") }
            for name in needed {
                guard Self.regularSize(directory.appending(path: name)) != nil else { throw LocalInstallError.missingFile(name) }
            }
            let data = try Data(contentsOf: directory.appending(path: "config.json"))
            let config = try JSONSerialization.jsonObject(with: data) as? [String: Any]
            guard config?["model_type"] as? String == entry.modelType else { throw LocalInstallError.wrongModel("model_type is not \(entry.modelType)") }
        case .gguf:
            let handle = try FileHandle(forReadingFrom: directory.appending(path: entry.weightsFile))
            defer { try? handle.close() }
            guard try handle.read(upToCount: 4) == Data("GGUF".utf8) else { throw LocalInstallError.wrongModel("not a GGUF file") }
        default:
            throw LocalInstallError.wrongModel("unknown engine")
        }
    }

    // MARK: - Install and delete

    /// Verifies every staged file, writes the receipt and moves the folder
    /// into place with one rename. An older revision of the same entry is
    /// removed only after that.
    @concurrent
    func promote(_ entry: LocalCatalogEntry, progress: @Sendable (Int) -> Void = { _ in }) async throws {
        let source = stagingDirectory(entry)
        for file in entry.files {
            let url = stagedFile(file, of: entry)
            do {
                try await Self.verify(url, expected: file, progress: progress)
            } catch let error as LocalInstallError where error.discardsFile {
                // A bad file must not be picked up again by a retry.
                try? FileManager.default.removeItem(at: url)
                throw error
            }
        }
        try validateContents(of: entry, in: source)
        try Task.checkCancellation()
        // Only allowlisted files travel into the installed folder.
        let allowed = Set(entry.files.map(\.path))
        for name in try FileManager.default.contentsOfDirectory(atPath: source.path) where !allowed.contains(name) {
            try FileManager.default.removeItem(at: source.appending(path: name))
        }
        let receipt = Receipt(entryID: entry.id, revision: entry.revision, files: entry.files.map {
            .init(path: $0.path, bytes: $0.bytes, sha256: $0.sha256, modified: Self.modified(stagedFile($0, of: entry)) ?? .distantPast)
        })
        try JSONEncoder().encode(receipt).write(to: source.appending(path: Self.receiptName), options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
        let target = installedDirectory(entry)
        if FileManager.default.fileExists(atPath: target.path) {
            _ = try FileManager.default.replaceItemAt(target, withItemAt: source)
        } else {
            try FileManager.default.moveItem(at: source, to: target)
        }
        for name in (try? FileManager.default.contentsOfDirectory(atPath: installed.path)) ?? []
        where name != entry.directoryName && name.dropLast(13) == entry.id {
            try? discard(installed.appending(path: name))
        }
    }

    /// Hashes installed files again after their dates changed, and records
    /// the new dates when they are still right.
    @concurrent
    func revalidate(_ entry: LocalCatalogEntry) async throws {
        let directory = installedDirectory(entry)
        let url = directory.appending(path: Self.receiptName)
        var receipt = try JSONDecoder().decode(Receipt.self, from: Data(contentsOf: url))
        for file in entry.files {
            try await Self.verify(directory.appending(path: file.path), expected: file)
        }
        for index in receipt.files.indices {
            receipt.files[index].modified = Self.modified(directory.appending(path: receipt.files[index].path)) ?? .distantPast
        }
        try JSONEncoder().encode(receipt).write(to: url, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
    }

    /// Removes only this entry's own folders.
    func delete(_ entry: LocalCatalogEntry) throws {
        for url in [installedDirectory(entry), stagingDirectory(entry)] where FileManager.default.fileExists(atPath: url.path) {
            try discard(url)
        }
    }

    func discardStaging(_ entry: LocalCatalogEntry) throws {
        let url = stagingDirectory(entry)
        if FileManager.default.fileExists(atPath: url.path) { try discard(url) }
    }

    /// Renames first, so an interrupted deletion never leaves a folder that
    /// looks installed.
    private func discard(_ url: URL) throws {
        try FileManager.default.createDirectory(at: trash, withIntermediateDirectories: true)
        let doomed = trash.appending(path: UUID().uuidString, directoryHint: .isDirectory)
        try FileManager.default.moveItem(at: url, to: doomed)
        try? FileManager.default.removeItem(at: doomed)
    }

    /// Removes partial downloads iOS left in the temporary folder: after a
    /// cancelled transfer, or when the app was closed during one. They can
    /// be gigabytes. A file that saved resume data still names is kept.
    /// Call only while nothing is transferring.
    func removeAbandonedPartials() {
        let manager = FileManager.default
        let prefix = "CFNetworkDownload_"
        let partials = ((try? manager.contentsOfDirectory(atPath: temporary.path)) ?? []).filter { $0.hasPrefix(prefix) && $0.hasSuffix(".tmp") }
        guard !partials.isEmpty else { return }
        var saved: [Data] = []
        for folder in (try? manager.contentsOfDirectory(at: staging, includingPropertiesForKeys: nil)) ?? [] {
            for name in (try? manager.contentsOfDirectory(atPath: folder.path)) ?? [] where name.hasSuffix(".resume") {
                // Resume data that cannot be read or names no file: which
                // partial it needs is unknown, so nothing is removed.
                guard let data = try? Data(contentsOf: folder.appending(path: name)), data.range(of: Data(prefix.utf8)) != nil else { return }
                saved.append(data)
            }
        }
        for name in partials where !saved.contains(where: { $0.range(of: Data(name.utf8)) != nil }) {
            try? manager.removeItem(at: temporary.appending(path: name))
        }
    }

    /// Removes folders no catalog entry can use any more, after an update
    /// dropped a model or moved it to a new revision. The app could neither
    /// run nor show them, so the user could never free the space.
    func removeUnlisted(keeping entries: [LocalCatalogEntry]) {
        // An empty catalog means it could not be read, not that every
        // model is gone.
        guard !entries.isEmpty else { return }
        let known = Set(entries.map(\.directoryName))
        for parent in [installed, staging] {
            for name in (try? FileManager.default.contentsOfDirectory(atPath: parent.path)) ?? [] where !known.contains(name) {
                try? discard(parent.appending(path: name, directoryHint: .isDirectory))
            }
        }
    }

    /// Finishes deletions a previous launch did not.
    func emptyTrash() {
        try? FileManager.default.removeItem(at: trash)
    }
}

nonisolated enum LocalInstallError: LocalizedError, Equatable {
    case missingFile(String)
    case wrongSize(String)
    case wrongHash(String)
    case wrongModel(String)
    case notEnoughSpace(needed: Int, free: Int)
    case unsafeRedirect
    case badStatus(Int)
    case tooLarge(String)
    case locked
    case unsafeSource(String)
    case unrecognized

    var discardsFile: Bool {
        switch self {
        case .wrongSize, .wrongHash, .missingFile: true
        default: false
        }
    }

    var errorDescription: String? {
        switch self {
        case .missingFile(let name): "\(name) is missing or is not a regular file."
        case .wrongSize(let name): "\(name) has the wrong size. It was not installed."
        case .wrongHash(let name): "\(name) does not match its expected checksum. It was not installed."
        case .wrongModel(let why): "These files are not the expected model (\(why))."
        case .notEnoughSpace(let needed, let free):
            "Not enough space: \(needed.formatted(.byteCount(style: .file))) needed, \(free.formatted(.byteCount(style: .file))) available."
        case .unsafeRedirect: "The download was redirected to an address that is not HTTPS, so it was stopped."
        case .badStatus(let status): "The download server answered with error \(status)."
        case .tooLarge(let name): "\(name) is larger than expected, so the download was stopped."
        case .locked: "The model files are locked. Unlock the device and try again."
        case .unsafeSource(let name): "\(name) is a link or is outside the chosen folder, so nothing was imported."
        case .unrecognized: "This is not a model this version of the app can run."
        }
    }
}
