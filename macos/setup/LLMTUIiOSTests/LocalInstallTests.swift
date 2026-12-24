import Foundation
@testable import LLMTUIiOS
import Testing

/// Downloading, importing, verifying, promoting and deleting model files.
@MainActor
@Suite(.serialized)
struct LocalInstallTests {
    private let root = temporaryFolder()
    private let entry = FakePack.entry()
    private var store: LocalModelStore { LocalModelStore(root: root) }

    private func makeManager(_ transfer: FakeTransfer = FakeTransfer(FakePack.serve()), entries: [LocalCatalogEntry]? = nil) -> LocalModelManager {
        let manager = LocalModelManager(
            catalog: LocalModelCatalog(version: 1, entries: entries ?? [entry]), store: store, transfer: transfer,
            defaults: UserDefaults(suiteName: "install-\(UUID().uuidString)")!
        )
        manager.retryDelay = .zero
        manager.freeBytes = { 10_000_000_000 }
        return manager
    }

    private func settle(_ manager: LocalModelManager) async -> LocalInstallState {
        #expect(await waitUntil { !manager.state(of: entry).isWorking })
        return manager.state(of: entry)
    }

    @Test func aVerifiedDownloadIsInstalledAndSurvivesRelaunch() async throws {
        let transfer = FakeTransfer(FakePack.serve())
        let manager = makeManager(transfer)
        manager.download(entry)
        #expect(await settle(manager) == .installed)
        #expect(transfer.requests.count == entry.files.count)
        #expect(transfer.requests.allSatisfy { $0.url.absoluteString.hasPrefix("https://huggingface.co/example/fake-pack/resolve/\(entry.revision)/") && !$0.cellular })
        #expect(!store.hasStaging(entry))
        let again = makeManager()
        again.refresh()
        #expect(again.state(of: entry) == .installed)
        #expect(try await again.open(entry.binding).directory == store.installedDirectory(entry))
        let values = try root.resourceValues(forKeys: [.isExcludedFromBackupKey])
        #expect(values.isExcludedFromBackup == true)
    }

    @Test func aWrongHashIsNeverInstalledAndIsFetchedAgain() async {
        let transfer = FakeTransfer { url, _, destination, _ in
            var data = FakePack.contents()[url.lastPathComponent]!
            if url.lastPathComponent == "model.safetensors" { data[0] ^= 1 }
            try data.write(to: destination)
        }
        let manager = makeManager(transfer)
        manager.download(entry)
        guard case .failed = await settle(manager) else { Issue.record("installed a bad file"); return }
        #expect(store.condition(of: entry) == .missing)
        transfer.set(FakePack.serve())
        let before = transfer.requests.count
        manager.download(entry)
        #expect(await settle(manager) == .installed)
        #expect(transfer.requests.count == before + 1, "only the bad file is fetched again")
    }

    @Test func aTruncatedFileIsRefused() async {
        let manager = makeManager(FakeTransfer { url, _, destination, _ in
            try FakePack.contents()[url.lastPathComponent]!.dropLast().write(to: destination)
        })
        manager.download(entry)
        guard case .failed = await settle(manager) else { Issue.record("installed a short file"); return }
        #expect(store.condition(of: entry) == .missing)
    }

    @Test func tooLittleSpaceStopsBeforeAnyTransfer() async {
        let transfer = FakeTransfer(FakePack.serve())
        let manager = makeManager(transfer)
        manager.freeBytes = { 10 }
        manager.download(entry)
        guard case .failed(let why) = await settle(manager) else { Issue.record("started"); return }
        #expect(why.contains("Not enough space") && transfer.requests.isEmpty)
    }

    @Test func aLostConnectionRetriesAFewTimesThenWaitsForTheUser() async {
        let transfer = FakeTransfer { _, _, _, _ in
            throw LocalTransferInterruption(resumeData: Data("resume".utf8), cancelled: false, underlying: URLError(.networkConnectionLost))
        }
        let manager = makeManager(transfer)
        manager.download(entry)
        guard case .paused = await settle(manager) else { Issue.record("not paused"); return }
        #expect(transfer.requests.count == LocalModelManager.maxRetries + 1)
        #expect(transfer.requests.dropFirst().allSatisfy { $0.resumed })
        transfer.set(FakePack.serve())
        manager.download(entry)
        #expect(await settle(manager) == .installed)
    }

    @Test func refusedResumeDataStartsTheFileAgainAndSaysSo() async throws {
        let transfer = FakeTransfer { url, resumeData, destination, _ in
            if resumeData != nil { throw LocalInstallError.wrongSize(url.lastPathComponent) }
            try FakePack.contents()[url.lastPathComponent]!.write(to: destination)
        }
        try store.prepareStaging(entry)
        try Data("stale".utf8).write(to: store.resumeFile(entry.files[0], of: entry))
        let manager = makeManager(transfer)
        manager.download(entry)
        #expect(await settle(manager) == .installed)
        #expect(manager.notes[entry.id]?.contains("starts again") == true)
    }

    @Test func pausingKeepsFinishedFilesAndDiscardingRemovesThem() async {
        let reached = Latch()
        let transfer = FakeTransfer { url, _, destination, _ in
            if url.lastPathComponent == "model.safetensors" {
                reached.open()
                try await Task.sleep(for: .seconds(60))
            }
            try FakePack.contents()[url.lastPathComponent]!.write(to: destination)
        }
        let manager = makeManager(transfer)
        manager.download(entry)
        await reached.wait()
        manager.pause(entry)
        guard case .paused = await settle(manager) else { Issue.record("not paused"); return }
        #expect(store.stagedBytes(entry) > 0)
        await manager.discard(entry)
        #expect(manager.state(of: entry) == .available && !store.hasStaging(entry))
    }

    @Test func aRelaunchFindsAnUnfinishedInstallAndCanFinishIt() async throws {
        // Everything downloaded, the app ended before the promotion.
        try store.prepareStaging(entry)
        try FakePack.write(FakePack.contents(), to: store.stagingDirectory(entry))
        let transfer = FakeTransfer(FakePack.serve())
        let manager = makeManager(transfer)
        manager.refresh()
        guard case .paused = manager.state(of: entry) else { Issue.record("staged files look installed"); return }
        await #expect(throws: LocalModelError.self) { _ = try await manager.open(entry.binding) }
        manager.download(entry)
        #expect(await settle(manager) == .installed)
        #expect(transfer.requests.isEmpty)
    }

    @Test func verificationWaitsWhileItWouldCompete() async {
        let manager = makeManager()
        var blocker: String? = "A reply is running."
        manager.verificationBlocker = { blocker }
        manager.download(entry)
        #expect(await settle(manager) == .paused("A reply is running."))
        #expect(store.condition(of: entry) == .missing)
        manager.resumeSuspended()
        #expect(manager.state(of: entry) == .paused("A reply is running."))
        blocker = nil
        manager.resumeSuspended()
        #expect(await settle(manager) == .installed)
    }

    @Test func verificationCanBeCancelledAndThenResumed() async throws {
        try store.prepareStaging(entry)
        try FakePack.write(FakePack.contents(), to: store.stagingDirectory(entry))
        let task = Task { try await store.promote(entry) }
        task.cancel()
        await #expect(throws: CancellationError.self) { try await task.value }
        #expect(store.condition(of: entry) == .missing && store.stagedBytes(entry) == entry.totalBytes)
        try await store.promote(entry)
        #expect(store.condition(of: entry) == .installed)
    }

    @Test func leavingTheAppPausesADownloadAndReturningContinuesIt() async {
        let reached = Latch()
        let transfer = FakeTransfer { _, _, _, _ in
            reached.open()
            try await Task.sleep(for: .seconds(60))
        }
        let manager = makeManager(transfer)
        manager.download(entry)
        await reached.wait()
        manager.suspend(onlyVerification: false, reason: "Paused while the app is not open.")
        #expect(await settle(manager) == .paused("Paused while the app is not open."))
        transfer.set(FakePack.serve())
        manager.resumeSuspended(foreground: true)
        #expect(await settle(manager) == .installed)
    }

    // MARK: - Damage and deletion

    @Test func missingChangedAndTouchedFilesAreToldApart() async throws {
        try await FakePack.install(entry, in: store)
        let weights = store.installedDirectory(entry).appending(path: "model.safetensors")
        let manager = makeManager()
        manager.refresh()
        try FileManager.default.setAttributes([.modificationDate: Date(timeIntervalSince1970: 1)], ofItemAtPath: weights.path)
        #expect(store.condition(of: entry) == .suspect)
        _ = try await manager.open(entry.binding)
        #expect(store.condition(of: entry) == .installed, "same bytes: the new date is recorded")
        var data = try Data(contentsOf: weights)
        data[0] ^= 1
        try data.write(to: weights)
        await #expect(throws: LocalModelError.damaged(entry.displayName)) { _ = try await manager.open(entry.binding) }
        guard case .damaged = manager.state(of: entry) else { Issue.record("not reported"); return }
        try FileManager.default.removeItem(at: weights)
        #expect(store.condition(of: entry) == .damaged)
    }

    @Test func deletingAndInstallingRepeatedlyLeavesNothingBehind() async {
        let manager = makeManager()
        for _ in 0..<3 {
            manager.download(entry)
            #expect(await settle(manager) == .installed)
            await manager.delete(entry)
            #expect(manager.state(of: entry) == .available)
            #expect(!FileManager.default.fileExists(atPath: store.installedDirectory(entry).path))
        }
        let trash = (try? FileManager.default.contentsOfDirectory(atPath: root.appending(path: "trash").path)) ?? []
        #expect(trash.isEmpty)
    }

    @Test func deletingOneModelLeavesTheOther() async throws {
        let other = FakePack.entry("other-pack")
        for item in [entry, other] { try await FakePack.install(item, in: store) }
        let manager = makeManager(entries: [entry, other])
        manager.refresh()
        await manager.delete(entry)
        #expect(store.condition(of: other) == .installed && manager.state(of: other) == .installed)
    }

    @Test func aNewRevisionReplacesTheOldOnlyOnceVerified() async throws {
        let next = FakePack.entry(seed: "two", revision: "b")
        try await FakePack.install(entry, in: store)
        try store.prepareStaging(next)
        try FakePack.write(FakePack.contents("wrong"), to: store.stagingDirectory(next))
        await #expect(throws: LocalInstallError.self) { try await store.promote(next) }
        #expect(store.condition(of: entry) == .installed)
        try FakePack.write(FakePack.contents("two"), to: store.stagingDirectory(next))
        try await store.promote(next)
        #expect(store.condition(of: next) == .installed && store.condition(of: entry) == .missing)
    }

    @Test func anUnrelatedStagedFileNeverReachesTheInstalledFolder() async throws {
        try store.prepareStaging(entry)
        try FakePack.write(FakePack.contents().merging(["evil.py": Data("x".utf8)]) { a, _ in a }, to: store.stagingDirectory(entry))
        try await store.promote(entry)
        let names = try FileManager.default.contentsOfDirectory(atPath: store.installedDirectory(entry).path)
        #expect(Set(names) == Set(entry.files.map(\.path) + ["receipt.json"]))
    }

    // MARK: - Leftovers

    private func partial(_ name: String) throws -> URL {
        try FileManager.default.createDirectory(at: store.temporary, withIntermediateDirectories: true)
        let url = store.temporary.appending(path: name)
        try Data("partial".utf8).write(to: url)
        return url
    }

    @Test func abandonedPartialDownloadsAreRemovedButAPausedOneIsKept() async throws {
        let needed = try partial("CFNetworkDownload_keep.tmp"), stray = try partial("CFNetworkDownload_stray.tmp"), other = try partial("someone-elses.tmp")
        try store.prepareStaging(entry)
        let resume = store.resumeFile(entry.files[0], of: entry)
        try PropertyListSerialization.data(fromPropertyList: ["NSURLSessionResumeInfoTempFileName": "CFNetworkDownload_keep.tmp"], format: .binary, options: 0).write(to: resume)
        let manager = makeManager()
        manager.refresh()
        func exists(_ url: URL) -> Bool { FileManager.default.fileExists(atPath: url.path) }
        #expect(exists(needed) && !exists(stray) && exists(other))
        await manager.discard(entry)
        #expect(!exists(needed) && exists(other), "discarding frees the partial file too")
    }

    @Test func unreadableResumeDataKeepsEveryPartial() throws {
        let stray = try partial("CFNetworkDownload_stray.tmp")
        try store.prepareStaging(entry)
        try Data("?".utf8).write(to: store.resumeFile(entry.files[0], of: entry))
        store.removeAbandonedPartials()
        #expect(FileManager.default.fileExists(atPath: stray.path))
    }

    @Test func deletingOrFinishingLeavesNoModelBytesBehind() async throws {
        let manager = makeManager()
        manager.download(entry)
        #expect(await settle(manager) == .installed)
        let stray = try partial("CFNetworkDownload_stray.tmp")
        await manager.delete(entry)
        #expect(!FileManager.default.fileExists(atPath: stray.path))
        let files = FileManager.default.enumerator(at: root, includingPropertiesForKeys: nil)?.compactMap { ($0 as? URL).flatMap(LocalModelStore.regularSize) } ?? []
        #expect(files.isEmpty)
    }

    @Test func modelsTheCatalogNoLongerListsAreRemoved() async throws {
        let old = FakePack.entry("dropped"), revised = FakePack.entry(revision: "b")
        for item in [old, revised, entry] { try await FakePack.install(item, in: store) }
        store.removeUnlisted(keeping: [])
        #expect(store.condition(of: old) == .installed, "an unreadable catalog removes nothing")
        makeManager().refresh()
        #expect(store.condition(of: old) == .missing && store.condition(of: revised) == .missing && store.condition(of: entry) == .installed)
    }

    /// Every shipped MLX entry must pass the last check before installing
    /// with exactly the files it lists: one rule meant for Bonsai once
    /// refused every other model after its whole download.
    @Test func everyCatalogModelPassesTheFinalCheckWithItsOwnFiles() throws {
        for entry in LocalModelCatalog.bundled().compatible {
            let folder = temporaryFolder("Final")
            defer { try? FileManager.default.removeItem(at: folder) }
            var contents = Dictionary(uniqueKeysWithValues: entry.files.map { ($0.path, Data("x".utf8)) })
            contents["config.json"] = Data(#"{"model_type":"\#(entry.modelType)"}"#.utf8)
            try FakePack.write(contents, to: folder)
            #expect(throws: Never.self, "\(entry.id)") { try store.validateContents(of: entry, in: folder) }
            try FileManager.default.removeItem(at: folder.appending(path: "tokenizer.json"))
            #expect(throws: LocalInstallError.missingFile("tokenizer.json")) { try store.validateContents(of: entry, in: folder) }
        }
        let bonsai = try #require(LocalModelCatalog.bundled().compatible.first)
        let folder = temporaryFolder("Final")
        try FakePack.write(FakePack.contents().filter { $0.key != "hadamard.json" }, to: folder)
        #expect(throws: LocalInstallError.missingFile("hadamard.json")) { try store.validateContents(of: bonsai, in: folder) }
    }

    // MARK: - Import

    @Test func anImportedFolderWorksAfterItsSourceIsGone() async throws {
        let source = temporaryFolder("Picked")
        try FakePack.write(FakePack.contents().merging(["README.md": Data("x".utf8)]) { a, _ in a }, to: source)
        let transfer = FakeTransfer(FakePack.serve())
        let manager = makeManager(transfer)
        manager.importModel(from: source)
        #expect(await settle(manager) == .installed)
        try FileManager.default.removeItem(at: source)
        _ = try await manager.open(entry.binding)
        #expect(transfer.requests.isEmpty)
    }

    @Test func linksMissingFilesAndOtherModelsAreRefused() throws {
        let source = temporaryFolder("Picked")
        try FakePack.write(FakePack.contents(), to: source)
        let weights = source.appending(path: "model.safetensors")
        let outside = temporaryFolder("Outside")
        try FakePack.write(FakePack.contents(), to: outside)
        try FileManager.default.removeItem(at: weights)
        #expect(throws: LocalInstallError.missingFile("model.safetensors")) { try LocalModelImporter.match(source, in: [entry]) }
        try FileManager.default.createSymbolicLink(at: weights, withDestinationURL: outside.appending(path: "model.safetensors"))
        #expect(throws: LocalInstallError.unsafeSource("model.safetensors")) { try LocalModelImporter.match(source, in: [entry]) }
        let link = temporaryFolder("Link")
        try FileManager.default.createSymbolicLink(at: link, withDestinationURL: outside)
        #expect(throws: LocalInstallError.self) { try LocalModelImporter.match(URL(filePath: link.path(percentEncoded: false).trimmingCharacters(in: ["/"]).withLeadingSlash), in: [entry]) }
        #expect(throws: LocalInstallError.unrecognized) { try LocalModelImporter.match(outside.appending(path: "config.json"), in: [entry]) }
    }

    @Test func withSeveralModelsTheProblemNamedIsThePickedOnes() throws {
        let other = FakePack.entry("other-pack", seed: "other, longer")
        let source = temporaryFolder("Picked")
        try FakePack.write(FakePack.contents("other, longer"), to: source)
        #expect(try LocalModelImporter.match(source, in: [entry, other]) == other)
        try FileManager.default.removeItem(at: source.appending(path: "tokenizer.json"))
        #expect(throws: LocalInstallError.missingFile("tokenizer.json")) { try LocalModelImporter.match(source, in: [entry, other]) }
    }

    @Test func aFileThatOnlyLooksRightFailsItsHash() async throws {
        let source = temporaryFolder("Picked")
        var contents = FakePack.contents()
        contents["model.safetensors"]![0] ^= 1
        try FakePack.write(contents, to: source)
        let manager = makeManager()
        manager.importModel(from: source)
        guard case .failed = await settle(manager) else { Issue.record("installed"); return }
        #expect(store.condition(of: entry) == .missing)
    }
}

private extension String {
    nonisolated var withLeadingSlash: String { "/" + self }
}

/// The real downloader against a scripted HTTP layer.
@Suite(.serialized)
struct LocalDownloaderTests {
    nonisolated final class Stub: URLProtocol, @unchecked Sendable {
        nonisolated(unsafe) static var answer: (URLRequest) -> (status: Int, headers: [String: String], body: Data, redirect: URL?) = { _ in (200, [:], Data(), nil) }
        nonisolated(unsafe) static var seen: [URLRequest] = []
        nonisolated(unsafe) static var stalls = false

        override class func canInit(with request: URLRequest) -> Bool { true }
        override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
        override func startLoading() {
            Self.seen.append(request)
            if Self.stalls { return }
            let answer = Self.answer(request)
            let response = HTTPURLResponse(url: request.url!, statusCode: answer.status, httpVersion: "HTTP/1.1", headerFields: answer.headers)!
            if let redirect = answer.redirect {
                client?.urlProtocol(self, wasRedirectedTo: URLRequest(url: redirect), redirectResponse: response)
                client?.urlProtocol(self, didFailWithError: URLError(.cancelled))
                return
            }
            client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
            client?.urlProtocol(self, didLoad: answer.body)
            client?.urlProtocolDidFinishLoading(self)
        }
        override func stopLoading() {}
    }

    private let source = URL(string: "https://huggingface.co/a/b/resolve/c/file")!
    private let destination = FileManager.default.temporaryDirectory.appending(path: "download-\(UUID().uuidString)")

    private func download(_ expected: Int, from url: URL? = nil) async throws {
        try await LocalModelDownloader(protocolClasses: [Stub.self])
            .download(url ?? source, expectedBytes: expected, resumeData: nil, allowsCellular: false, destination: destination) { _ in }
    }

    init() {
        Stub.seen = []
        Stub.stalls = false
    }

    @Test func aFileIsMovedIntoPlaceWithoutCredentials() async throws {
        Stub.answer = { _ in (200, ["Content-Length": "5"], Data("hello".utf8), nil) }
        try await download(5)
        #expect(try Data(contentsOf: destination) == Data("hello".utf8))
        let request = try #require(Stub.seen.first)
        #expect(request.value(forHTTPHeaderField: "Authorization") == nil && request.value(forHTTPHeaderField: "Cookie") == nil)
        #expect(!request.allowsCellularAccess)
    }

    @Test func errorsAndWrongSizesLeaveNothing() async {
        Stub.answer = { _ in (404, [:], Data("hello".utf8), nil) }
        await #expect(throws: LocalInstallError.badStatus(404)) { try await download(5) }
        Stub.answer = { _ in (200, [:], Data("hell".utf8), nil) }
        await #expect(throws: LocalInstallError.self) { try await download(5) }
        Stub.answer = { _ in (200, ["Content-Length": "50"], Data(repeating: 1, count: 50), nil) }
        await #expect(throws: LocalInstallError.self) { try await download(5) }
        #expect(!FileManager.default.fileExists(atPath: destination.path))
    }

    @Test func aPlainHTTPAddressIsRefused() async {
        await #expect(throws: LocalInstallError.unsafeRedirect) { try await download(5, from: URL(string: "http://huggingface.co/x")!) }
        Stub.answer = { _ in (302, [:], Data(), URL(string: "http://cdn.example/x")!) }
        await #expect(throws: LocalInstallError.unsafeRedirect) { try await download(5) }
        #expect(!Stub.seen.contains { $0.url?.scheme == "http" })
    }

    @Test(.timeLimit(.minutes(1))) func cancellingEndsTheTransferAtAnyMoment() async {
        Stub.stalls = true
        for delay in [0, 0, 0, 20, 100] {
            let task = Task { try await download(5) }
            if delay > 0 { try? await Task.sleep(for: .milliseconds(delay)) }
            task.cancel()
            await #expect(throws: (any Error).self) { try await task.value }
        }
    }
}
