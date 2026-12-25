import Foundation
import Observation
import os

/// Where one catalog model stands on this device.
nonisolated enum LocalInstallState: Equatable, Sendable {
    case available
    case transferring(done: Int, total: Int)
    /// Stopped with its progress kept; `reason` says why.
    case paused(String)
    case verifying(done: Int, total: Int)
    case installed
    case deleting
    case incompatible(String)
    case damaged(String)
    case failed(String)

    var isWorking: Bool {
        switch self {
        case .transferring, .verifying, .deleting: true
        default: false
        }
    }
}

/// Downloads, imports, verifies and deletes models, one at a time. Chats
/// never start any of this; only Manage Models does.
@MainActor
@Observable
final class LocalModelManager {
    let catalog: LocalModelCatalog
    @ObservationIgnored let store: LocalModelStore
    private(set) var states: [String: LocalInstallState] = [:]
    /// A short note about the last transfer, such as a clean restart.
    private(set) var notes: [String: String] = [:]
    var allowsCellular: Bool {
        didSet { defaults.set(allowsCellular, forKey: Self.cellularKey) }
    }
    /// Downloaded models stay opt-in until device measurements exist.
    var experimentalEnabled: Bool {
        didSet { defaults.set(experimentalEnabled, forKey: Self.experimentalKey) }
    }
    static let cellularKey = "iosLocalModelsCellular"
    static let experimentalKey = "iosLocalModelsExperimental"

    @ObservationIgnored private let transfer: any LocalFileTransfer
    @ObservationIgnored private let defaults: UserDefaults
    @ObservationIgnored private var work: (entryID: String, id: UUID, task: Task<Void, Never>)?
    @ObservationIgnored private var refreshed = false
    /// Why verification may not run now, or nil. Hashing gigabytes must not
    /// compete with a reply or add heat.
    @ObservationIgnored var verificationBlocker: () -> String? = { nil }
    /// Entries whose verification waits for `verificationBlocker` to clear.
    @ObservationIgnored private var waiting: Set<String> = []
    @ObservationIgnored private var pauseReason: String?
    /// Runs before files are removed: cancels and frees the model.
    @ObservationIgnored var beforeDelete: (LocalModelBinding) async -> Void = { _ in }
    @ObservationIgnored var freeBytes: () -> Int?
    /// How often a dropped connection is retried before the user is asked.
    static let maxRetries = 3
    @ObservationIgnored var retryDelay = Duration.seconds(2)
    static let spareBytes = 300_000_000

    init(
        catalog: LocalModelCatalog = .bundled(), store: LocalModelStore = LocalModelStore(),
        transfer: any LocalFileTransfer = LocalModelDownloader(), defaults: UserDefaults = .standard
    ) {
        self.catalog = catalog
        self.store = store
        self.transfer = transfer
        self.defaults = defaults
        allowsCellular = defaults.bool(forKey: Self.cellularKey)
        experimentalEnabled = defaults.bool(forKey: Self.experimentalKey)
        freeBytes = { store.freeBytes() }
    }

    func state(of entry: LocalCatalogEntry) -> LocalInstallState { states[entry.id] ?? .available }

    /// Installed models this build can run.
    var installedEntries: [LocalCatalogEntry] {
        catalog.compatible.filter { state(of: $0) == .installed }
    }

    /// Reads what is on disk: once, or again when `force` is set. Cheap (no
    /// hashing), and does nothing at all when no model was ever stored.
    func refresh(force: Bool = false) {
        guard force || !refreshed else { return }
        refreshed = true
        guard store.exists else { return }
        store.emptyTrash()
        store.removeUnlisted(keeping: catalog.entries)
        removeLeftovers()
        for entry in catalog.entries where !state(of: entry).isWorking { refreshState(entry) }
    }

    private func removeLeftovers() {
        guard work == nil else { return }
        store.removeAbandonedPartials()
    }

    private func refreshState(_ entry: LocalCatalogEntry) {
        let state: LocalInstallState
        switch store.condition(of: entry) {
        case .installed, .suspect: state = entry.backend == LocalBuild.downloadedBackend ? .installed : .incompatible("Needs the \(entry.backend.title) build of the app.")
        case .damaged: state = .damaged("Files are missing or changed. Delete and download again.")
        case .locked: state = .paused("Locked. Unlock the device to check the files.")
        case .missing:
            state = store.hasStaging(entry) ? .paused("Not finished. Resume to continue where it stopped.") : .available
        }
        states[entry.id] = state
    }

    // MARK: - Install

    /// Starts or continues a download. Files already staged are kept.
    func download(_ entry: LocalCatalogEntry) {
        isImporting = false
        begin(entry) { [self] id in
            try prepare(entry)
            try await transferFiles(entry, id: id)
            try await verifyAndPromote(entry, id: id)
        }
    }

    func importModel(from source: URL) {
        let entry: LocalCatalogEntry
        let scoped = source.startAccessingSecurityScopedResource()
        do {
            entry = try LocalModelImporter.match(source, in: catalog.compatible)
        } catch {
            if scoped { source.stopAccessingSecurityScopedResource() }
            importError = error.localizedDescription
            return
        }
        guard work == nil else {
            if scoped { source.stopAccessingSecurityScopedResource() }
            importError = "Another model is still being downloaded or checked. One runs at a time."
            return
        }
        isImporting = true
        let started = begin(entry) { [self] id in
            defer { if scoped { source.stopAccessingSecurityScopedResource() } }
            try prepare(entry)
            let total = entry.totalBytes
            let counter = LocalByteCounter()
            try await LocalModelImporter.stage(source, as: entry, store: store) { [weak self] count in
                guard let done = counter.add(count) else { return }
                Task { @MainActor [weak self] in self?.report(entry, id: id, .transferring(done: done, total: total)) }
            }
            try await verifyAndPromote(entry, id: id)
        }
        if !started, scoped { source.stopAccessingSecurityScopedResource() }
    }

    /// Why the last import was refused before anything was copied.
    var importError: String?

    @discardableResult
    private func begin(_ entry: LocalCatalogEntry, _ body: @escaping (UUID) async throws -> Void) -> Bool {
        guard entry.backend == LocalBuild.downloadedBackend else {
            states[entry.id] = .incompatible("Needs the \(entry.backend.title) build of the app.")
            return false
        }
        guard work == nil else {
            importError = "Another model is still being downloaded or checked. One runs at a time."
            return false
        }
        guard state(of: entry) != .installed, state(of: entry) != .deleting else { return false }
        waiting.remove(entry.id)
        notes[entry.id] = nil
        pauseReason = nil
        states[entry.id] = .transferring(done: store.stagedBytes(entry), total: entry.totalBytes)
        let id = UUID()
        let task = Task { [weak self] in
            var end: LocalInstallState = .installed
            do {
                try await body(id)
            } catch let hold as VerificationHold {
                end = .paused(hold.reason)
                self?.waiting.insert(entry.id)
            } catch is CancellationError {
                end = .paused(self?.pauseReason ?? "Paused.")
            } catch let interruption as LocalTransferInterruption {
                end = interruption.cancelled
                    ? .paused(self?.pauseReason ?? "Paused.")
                    : .paused("The connection was lost (\(interruption.underlying.localizedDescription)). Resume to continue.")
            } catch {
                end = .failed(error.localizedDescription)
            }
            guard let self, self.work?.id == id else { return }
            self.work = nil
            self.states[entry.id] = end
            self.removeLeftovers()
        }
        work = (entry.id, id, task)
        return true
    }

    private func report(_ entry: LocalCatalogEntry, id: UUID, _ state: LocalInstallState) {
        guard work?.id == id else { return }
        states[entry.id] = state
    }

    private func prepare(_ entry: LocalCatalogEntry) throws {
        try store.prepareStaging(entry)
        let needed = entry.totalBytes - store.stagedBytes(entry) + Self.spareBytes
        guard let free = freeBytes() else { return }
        guard free >= needed else { throw LocalInstallError.notEnoughSpace(needed: needed, free: free) }
    }

    private func transferFiles(_ entry: LocalCatalogEntry, id: UUID) async throws {
        let total = entry.totalBytes
        for file in entry.files {
            let destination = store.stagedFile(file, of: entry)
            if LocalModelStore.regularSize(destination) == file.bytes { continue }
            guard let url = entry.url(for: file) else { throw LocalInstallError.unrecognized }
            let resumeURL = store.resumeFile(file, of: entry)
            let before = store.stagedBytes(entry)
            var retries = 0
            while true {
                try Task.checkCancellation()
                let resumeData = try? Data(contentsOf: resumeURL)
                let throttle = LocalByteCounter()
                do {
                    try await transfer.download(url, expectedBytes: file.bytes, resumeData: resumeData, allowsCellular: allowsCellular, destination: destination) { [weak self] bytes in
                        guard throttle.shouldReport(bytes) else { return }
                        Task { @MainActor [weak self] in self?.report(entry, id: id, .transferring(done: before + bytes, total: total)) }
                    }
                    try? FileManager.default.removeItem(at: resumeURL)
                    break
                } catch let interruption as LocalTransferInterruption {
                    if let data = interruption.resumeData {
                        try? data.write(to: resumeURL, options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication])
                    } else if resumeData != nil, !interruption.cancelled {
                        // The kept progress was refused: start the file over
                        // and say so.
                        try? FileManager.default.removeItem(at: resumeURL)
                        notes[entry.id] = "The partial download could not be continued, so \(file.path) starts again."
                    }
                    if interruption.cancelled || Task.isCancelled { throw interruption }
                    retries += 1
                    guard retries <= Self.maxRetries else { throw interruption }
                    try await Task.sleep(for: retryDelay * retries)
                } catch let error as LocalInstallError where resumeData != nil {
                    // An expired source or a range that did not add up.
                    try? FileManager.default.removeItem(at: resumeURL)
                    if error == .unsafeRedirect { throw error }
                    notes[entry.id] = "The partial download could not be continued, so \(file.path) starts again."
                    retries += 1
                    guard retries <= Self.maxRetries else { throw error }
                }
            }
        }
    }

    private struct VerificationHold: Error { let reason: String }

    private func verifyAndPromote(_ entry: LocalCatalogEntry, id: UUID) async throws {
        try Task.checkCancellation()
        if let reason = verificationBlocker() { throw VerificationHold(reason: reason) }
        let total = entry.totalBytes
        states[entry.id] = .verifying(done: 0, total: total)
        let counter = LocalByteCounter()
        try await store.promote(entry) { [weak self] count in
            guard let done = counter.add(count) else { return }
            Task { @MainActor [weak self] in self?.report(entry, id: id, .verifying(done: done, total: total)) }
        }
    }

    // MARK: - Pause, resume, delete

    func pause(_ entry: LocalCatalogEntry, reason: String = "Paused.") {
        guard let work, work.entryID == entry.id else { return }
        pauseReason = reason
        work.task.cancel()
    }

    /// Stops and forgets a download that is not installed.
    func discard(_ entry: LocalCatalogEntry) async {
        guard state(of: entry) != .installed else { return }
        await stopWork(on: entry)
        waiting.remove(entry.id)
        try? store.discardStaging(entry)
        removeLeftovers()
        notes[entry.id] = nil
        refreshState(entry)
    }

    private func stopWork(on entry: LocalCatalogEntry) async {
        guard let work, work.entryID == entry.id else { return }
        work.task.cancel()
        await work.task.value
    }

    /// Set when leaving the foreground cut a transfer, so returning
    /// continues it without a tap.
    @ObservationIgnored private var resumeOnForeground: String?
    /// Whether the running work copies files the user picked.
    @ObservationIgnored private var isImporting = false

    /// Stops transfers and hashing when the app leaves the foreground, or
    /// hashing alone when a reply starts or the device gets warm.
    func suspend(onlyVerification: Bool, reason: String) {
        guard let work, let entry = catalog.entries.first(where: { $0.id == work.entryID }) else { return }
        if onlyVerification {
            guard case .verifying = state(of: entry) else { return }
            waiting.insert(entry.id)
        } else {
            // An import that was cut has files only the user can offer
            // again. Continuing it as a download would fetch gigabytes
            // nobody asked for.
            if isImporting, store.stagedBytes(entry) < entry.totalBytes {
                pause(entry, reason: "The import was interrupted. Import the files again, or choose Resume to download the rest.")
                return
            }
            resumeOnForeground = entry.id
        }
        pause(entry, reason: reason)
    }

    /// Continues what `suspend` stopped, once conditions allow.
    func resumeSuspended(foreground: Bool = false) {
        guard work == nil, verificationBlocker() == nil else { return }
        let id = foreground ? (resumeOnForeground ?? waiting.first) : waiting.first
        if foreground { resumeOnForeground = nil }
        guard let id, let entry = catalog.entries.first(where: { $0.id == id }), case .paused = state(of: entry) else { return }
        download(entry)
    }

    /// Deletes a model's files. Chats bound to it stay, and stay local.
    func delete(_ entry: LocalCatalogEntry) async {
        guard state(of: entry) != .deleting else { return }
        await stopWork(on: entry)
        states[entry.id] = .deleting
        await beforeDelete(entry.binding)
        do {
            try store.delete(entry)
            removeLeftovers()
            states[entry.id] = .available
        } catch {
            refreshState(entry)
            importError = error.localizedDescription
        }
        waiting.remove(entry.id)
        notes[entry.id] = nil
    }

    /// The verified files for a reply. Hashes again only when the files'
    /// dates changed since they were installed.
    func open(_ binding: LocalModelBinding) async throws -> LocalEngineModel {
        guard let entry = catalog.entry(for: binding), entry.backend == LocalBuild.downloadedBackend else {
            throw LocalModelError.notInstalled(binding.displayName)
        }
        if state(of: entry) == .deleting { throw LocalModelError.notInstalled(binding.displayName) }
        switch store.condition(of: entry) {
        case .installed: break
        case .suspect:
            do {
                try await store.revalidate(entry)
            } catch is CancellationError {
                throw CancellationError()
            } catch {
                states[entry.id] = .damaged(error.localizedDescription)
                throw LocalModelError.damaged(entry.displayName)
            }
        case .damaged:
            refreshState(entry)
            throw LocalModelError.damaged(entry.displayName)
        case .locked: throw LocalModelError.locked
        case .missing:
            refreshState(entry)
            throw LocalModelError.notInstalled(entry.displayName)
        }
        if state(of: entry) == .deleting { throw LocalModelError.notInstalled(binding.displayName) }
        return LocalEngineModel(binding: binding, directory: store.installedDirectory(entry), entry: entry)
    }
}

/// Adds up bytes across threads and reports at most every 4 MB or 1%, so
/// progress does not redraw the screen thousands of times.
nonisolated final class LocalByteCounter: Sendable {
    private let state = OSAllocatedUnfairLock(initialState: (total: 0, reported: 0))
    private static let step = 4_000_000

    func add(_ count: Int) -> Int? {
        state.withLock {
            $0.total += count
            guard $0.total - $0.reported >= Self.step else { return nil }
            $0.reported = $0.total
            return $0.total
        }
    }

    func shouldReport(_ total: Int) -> Bool {
        state.withLock {
            guard total - $0.reported >= Self.step || total < $0.reported else { return false }
            $0.reported = total
            return true
        }
    }
}
