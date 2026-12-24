import CryptoKit
import Foundation
import os
@testable import LLMTUIiOS

/// Something a test opens by hand. `wait` ignores cancellation on purpose:
/// it stands in for native work that cannot stop at once.
nonisolated final class Latch: Sendable {
    private let state = OSAllocatedUnfairLock<(open: Bool, waiters: [CheckedContinuation<Void, Never>])>(initialState: (false, []))

    func open() {
        let waiters = state.withLock { state in
            defer { state = (true, []) }
            return state.waiters
        }
        waiters.forEach { $0.resume() }
    }

    func wait() async {
        await withCheckedContinuation { continuation in
            let isOpen = state.withLock { state in
                if !state.open { state.waiters.append(continuation) }
                return state.open
            }
            if isOpen { continuation.resume() }
        }
    }
}

/// An engine a test scripts. It records every call, and how many replies
/// ran at the same time, which must never exceed one.
nonisolated final class FakeLocalEngine: LocalEngine {
    typealias Generate = @Sendable (LocalTurnRequest, @escaping @Sendable (LocalEvent) async -> Void) async throws -> LocalTurnOutcome

    struct Log {
        var calls: [String] = []
        var requests: [LocalTurnRequest] = []
        var running = 0
        var mostRunning = 0
        var onMainThread = false
    }

    private let log = OSAllocatedUnfairLock(uncheckedState: Log())
    private let script: OSAllocatedUnfairLock<Generate>
    private let onLoad: OSAllocatedUnfairLock<@Sendable () async throws -> Void>
    private let onUnload: OSAllocatedUnfairLock<@Sendable () async -> Void>

    init(_ generate: @escaping Generate = FakeLocalEngine.reply("Paris")) {
        script = OSAllocatedUnfairLock(uncheckedState: generate)
        onLoad = OSAllocatedUnfairLock(uncheckedState: {})
        onUnload = OSAllocatedUnfairLock(uncheckedState: {})
    }

    static func reply(_ pieces: String..., finish: LocalTurnOutcome.Finish = .complete) -> Generate {
        { _, emit in
            for piece in pieces { await emit(.append(piece)) }
            return LocalTurnOutcome(finish: finish)
        }
    }

    func setGenerate(_ value: @escaping Generate) { script.withLockUnchecked { $0 = value } }
    func setLoad(_ value: @escaping @Sendable () async throws -> Void) { onLoad.withLockUnchecked { $0 = value } }
    func setUnload(_ value: @escaping @Sendable () async -> Void) { onUnload.withLockUnchecked { $0 = value } }
    var calls: [String] { log.withLockUnchecked { $0.calls } }
    var requests: [LocalTurnRequest] { log.withLockUnchecked { $0.requests } }
    var mostRunning: Int { log.withLockUnchecked { $0.mostRunning } }

    func load(_ model: LocalEngineModel) async throws {
        log.withLockUnchecked { $0.calls.append("load \(model.binding.modelID)") }
        try await onLoad.withLockUnchecked { $0 }()
    }

    func generate(
        _ request: LocalTurnRequest, gate: LocalComputeGate,
        emit: @escaping @Sendable (LocalEvent) async -> Void
    ) async throws -> LocalTurnOutcome {
        log.withLockUnchecked {
            $0.calls.append("generate")
            $0.requests.append(request)
            $0.running += 1
            $0.mostRunning = max($0.mostRunning, $0.running)
        }
        defer {
            log.withLockUnchecked {
                $0.running -= 1
                $0.calls.append("drained")
            }
        }
        return try await script.withLockUnchecked { $0 }(request, emit)
    }

    func unload() async {
        await onUnload.withLockUnchecked { $0 }()
        log.withLockUnchecked { $0.calls.append("unload") }
    }
}

/// A download a test scripts.
nonisolated final class FakeTransfer: LocalFileTransfer {
    typealias Body = @Sendable (_ url: URL, _ resumeData: Data?, _ destination: URL, _ progress: @Sendable (Int) -> Void) async throws -> Void
    private let body: OSAllocatedUnfairLock<Body>
    private let seen = OSAllocatedUnfairLock<[(url: URL, resumed: Bool, cellular: Bool)]>(initialState: [])

    init(_ body: @escaping Body) { self.body = OSAllocatedUnfairLock(uncheckedState: body) }
    func set(_ value: @escaping Body) { body.withLockUnchecked { $0 = value } }
    var requests: [(url: URL, resumed: Bool, cellular: Bool)] { seen.withLock { $0 } }

    func download(
        _ url: URL, expectedBytes: Int, resumeData: Data?, allowsCellular: Bool, destination: URL,
        progress: @escaping @Sendable (Int) -> Void
    ) async throws {
        seen.withLock { $0.append((url, resumeData != nil, allowsCellular)) }
        try await body.withLockUnchecked { $0 }(url, resumeData, destination, progress)
    }
}

/// Fails and records every request of the session it is installed in.
nonisolated final class NetworkRecorder: URLProtocol, @unchecked Sendable {
    private static let seen = OSAllocatedUnfairLock<[URL]>(initialState: [])
    static var requests: [URL] { seen.withLock { $0 } }
    static func reset() { seen.withLock { $0 = [] } }

    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    override func startLoading() {
        if let url = request.url { Self.seen.withLock { $0.append(url) } }
        client?.urlProtocol(self, didFailWithError: URLError(.notConnectedToInternet))
    }
    override func stopLoading() {}
}

/// A tiny pack with the file names of the real one.
nonisolated enum FakePack {
    static func contents(_ seed: String = "one") -> [String: Data] {
        [
            "config.json": Data(#"{"model_type":"prism_hadamard_qwen35"}"#.utf8),
            "tokenizer.json": Data("{}".utf8), "tokenizer_config.json": Data("{} ".utf8),
            "chat_template.jinja": Data("template".utf8), "hadamard.json": Data("[]".utf8),
            "model.safetensors": Data("weights \(seed)".utf8)
        ]
    }

    static func entry(_ id: String = "fake-pack", seed: String = "one", revision: Character = "a", headroom: Int = 1_000) -> LocalCatalogEntry {
        LocalCatalogEntry(
            id: id, displayName: "Fake \(id)", summary: "For tests", backend: LocalBuild.downloadedBackend,
            repository: "example/\(id)", revision: String(repeating: revision, count: 40), modelType: "prism_hadamard_qwen35",
            architecture: "test", template: "test", weightsFile: "model.safetensors", license: "Apache-2.0", notice: "none",
            engineRequirement: "none", capabilities: ["text"], testedProfiles: [], requiredHeadroomBytes: headroom,
            sampling: LocalSampling(temperature: 0.7, topP: 0.8, topK: 20, minP: 0, presencePenalty: 1.5, repeatPenalty: 1), licenseTexts: [],
            files: contents(seed).sorted { $0.key < $1.key }.map { name, data in
                .init(path: name, bytes: data.count, sha256: SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined())
            }
        )
    }

    static func write(_ contents: [String: Data], to folder: URL) throws {
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        for (name, data) in contents { try data.write(to: folder.appending(path: name)) }
    }

    /// Installs a pack the way the app does: staged, verified, promoted.
    static func install(_ entry: LocalCatalogEntry, seed: String = "one", in store: LocalModelStore) async throws {
        try store.prepareStaging(entry)
        try write(contents(seed), to: store.stagingDirectory(entry))
        try await store.promote(entry)
    }

    static func serve(_ seed: String = "one") -> FakeTransfer.Body {
        { url, _, destination, progress in
            let data = contents(seed)[url.lastPathComponent] ?? Data()
            try data.write(to: destination)
            progress(data.count)
        }
    }
}

nonisolated func temporaryFolder(_ name: String = "LocalModels") -> URL {
    FileManager.default.temporaryDirectory.appending(path: "\(name)-\(UUID().uuidString)", directoryHint: .isDirectory)
}

/// An app model whose engine, files, device conditions and network are fakes.
@MainActor
struct LocalWorld {
    let base = temporaryFolder("LocalWorld")
    let engine: FakeLocalEngine
    let entries: [LocalCatalogEntry]
    let store: LocalModelStore
    let manager: LocalModelManager
    let monitor = LocalResourceMonitor(usesSystem: false)
    let runtime: LocalRuntimeCoordinator
    let defaults = UserDefaults(suiteName: "local-world-\(UUID().uuidString)")!
    let model: MobileAppModel
    let server = MobileProviderProfile(name: "Server", baseURL: "http://127.0.0.1:9", model: "remote-model", contextWindow: 8_192)
    var pack: LocalModelBinding { entries[0].binding }

    init(engine: FakeLocalEngine = FakeLocalEngine(), installed: Int = 1, entries: [LocalCatalogEntry] = [FakePack.entry(), FakePack.entry("second-pack")]) async throws {
        NetworkRecorder.reset()
        self.engine = engine
        self.entries = entries
        store = LocalModelStore(root: base.appending(path: "Models"))
        for entry in entries.prefix(installed) { try await FakePack.install(entry, in: store) }
        manager = LocalModelManager(catalog: LocalModelCatalog(version: 1, entries: entries), store: store, transfer: FakeTransfer(FakePack.serve()), defaults: defaults)
        manager.experimentalEnabled = true
        manager.retryDelay = .zero
        manager.freeBytes = { 10_000_000_000 }
        runtime = LocalRuntimeCoordinator { _ in engine }
        monitor.simulate { $0.headroomBytes = 8_000_000_000 }
        model = Self.makeModel(base: base, manager: manager, runtime: runtime, monitor: monitor, defaults: defaults)
        model.profiles = [server]
        model.activeProfileID = server.id
    }

    static func makeModel(base: URL, manager: LocalModelManager, runtime: LocalRuntimeCoordinator, monitor: LocalResourceMonitor, defaults: UserDefaults) -> MobileAppModel {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.protocolClasses = [NetworkRecorder.self]
        let model = MobileAppModel(
            conversationStore: MobileConversationStore(directory: base.appending(path: "Conversations")),
            documentStore: DocumentStore(root: base.appending(path: "Attachments")),
            runtime: MobileChatRuntime(session: URLSession(configuration: configuration)),
            graphStore: TaskGraphStore(directory: base.appending(path: "Graphs")),
            localModels: manager, localRuntime: runtime, localMonitor: monitor, localDefaults: defaults
        )
        model.checkSystemModel = { .ready }
        return model
    }

    /// Opens a new on-device chat and returns its ID.
    @discardableResult
    func startLocalChat(_ binding: LocalModelBinding? = nil) -> UUID {
        model.selectLocalModel(binding ?? pack)
        return model.newConversation()
    }

    func send(_ text: String) {
        model.draft = text
        model.send()
    }

    func idle() async -> Bool { await waitUntil { !model.isGenerating } }
}
