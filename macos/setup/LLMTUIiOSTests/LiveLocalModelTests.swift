import Foundation
#if canImport(FoundationModels)
import FoundationModels
#endif
#if LOCAL_MLX
import MLX
import MLXLLM
import MLXLMCommon
#endif
import Testing
import UIKit
@testable import LLMTUIiOS

/// Opt-in tests with real on-device models. Nothing here downloads
/// anything, and nothing runs in a plain `xcodebuild test` or CI. Pass the
/// variables with the `TEST_RUNNER_` prefix:
///
///     LLMTUI_IOS_LOCAL_APPLE=1        Apple's system model
///     LLMTUI_IOS_LOCAL_MLX=1          the installed MLX pack, direct engine
///     LLMTUI_IOS_LOCAL_MEMORY=1       that unloading gives the memory back
///     LLMTUI_IOS_LOCAL_BRIDGE=1       the same pack through iOS 27 sessions
///     LLMTUI_IOS_LOCAL_GGUF=1         the installed Q2_0 file, llama.cpp
///     LLMTUI_IOS_LOCAL_PERF=apple|mlx|gguf timings, see On-Device-Testing.md
///     LLMTUI_IOS_LOCAL_MODEL=id       which installed model, by catalog ID
///     LLMTUI_IOS_LOCAL_TOKENIZER=dir  only the small tokenizer files, one
///                                     subfolder per catalog ID
///
/// This file is also built into the llama.cpp comparison target.
/// The model is the one installed through the app's own Manage Models:
/// the tests run inside the app and use its verified files.
enum LiveLocal {
    static let environment = ProcessInfo.processInfo.environment
    static func on(_ name: String) -> Bool { environment["LLMTUI_IOS_LOCAL_\(name)"] == "1" }
    static var performance: String? { environment["LLMTUI_IOS_LOCAL_PERF"].flatMap { $0.isEmpty ? nil : $0 } }
    static var tokenizerFolder: String? { environment["LLMTUI_IOS_LOCAL_TOKENIZER"].flatMap { $0.isEmpty ? nil : $0 } }

    @MainActor static func installedModel() async throws -> LocalEngineModel {
        let manager = LocalModelManager()
        manager.refresh()
        let id = environment["LLMTUI_IOS_LOCAL_MODEL"].flatMap { $0.isEmpty ? nil : $0 }
        let entry = try #require(manager.catalog.compatible.first { id == nil || $0.id == id })
        return try await manager.open(entry.binding)
    }

    static func request(_ binding: LocalModelBinding, _ messages: [LocalPromptMessage], replyTokens: Int = 64) -> LocalTurnRequest {
        LocalTurnRequest(
            generationID: UUID(), conversationID: UUID(), binding: binding, instructions: MobileAppModel.localInstructions, messages: messages,
            limits: LocalTurnLimits(contextTokens: LocalResourcePolicy.contextTokens, replyTokens: replyTokens, prefillBatch: LocalResourcePolicy.prefillBatch)
        )
    }

    static func user(_ text: String) -> LocalPromptMessage { .init(role: .user, text: text) }
    static func assistant(_ text: String) -> LocalPromptMessage { .init(role: .assistant, text: text) }

    nonisolated final class Text: @unchecked Sendable {
        private let lock = NSLock()
        private var value = ""
        private var dropped = 0
        var text: String { lock.withLock { value } }
        var trimmed: Int { lock.withLock { dropped } }
        func apply(_ event: LocalEvent) {
            lock.withLock {
                switch event {
                case .append(let piece): value += piece
                case .replace(let whole): value = whole
                case .trimmed(let turns): dropped = turns
                }
            }
        }
    }

    static func ask(_ engine: any LocalEngine, _ request: LocalTurnRequest) async throws -> (text: String, trimmed: Int, outcome: LocalTurnOutcome) {
        let text = Text()
        let outcome = try await engine.generate(request, gate: LocalComputeGate()) { text.apply($0) }
        return (text.text, text.trimmed, outcome)
    }

    /// The checks every engine must pass. Loose about wording, strict about
    /// memory between chats, visible control tokens and cancellation.
    static func smokeTest(_ engine: any LocalEngine, binding: LocalModelBinding) async throws {
        let capital = try await ask(engine, request(binding, [user("Reply only with the capital of France")]))
        #expect(capital.text.contains("Paris"), "\(capital.text)")
        #expect(!capital.text.contains("<|") && !capital.text.contains("<think>"))

        let recall = try await ask(engine, request(binding, [
            user("Remember this code: KIWI-4711. Reply only with OK."), assistant("OK"), user("Which code did I give you? Reply only with the code.")
        ]))
        #expect(recall.text.contains("4711"), "\(recall.text)")

        let fresh = try await ask(engine, request(binding, [user("Did I give you a code earlier in this chat? If you do not know one, reply only with NO.")]))
        #expect(!fresh.text.contains("4711"), "state leaked between chats")

        // Longer than Apple's 8,192 tokens and the app's 4,096.
        let long = (0..<120).flatMap { [user("Note \($0): " + String(repeating: "the river runs past the old mill. ", count: 20)), assistant("Noted.")] }
        let trimmed = try await ask(engine, request(binding, long + [user("Reply only with the capital of France")]))
        #expect(trimmed.trimmed > 0 && !trimmed.text.isEmpty)

        let limited = try await ask(engine, request(binding, [user("Count from 1 to 200 in words.")], replyTokens: 16))
        #expect(limited.outcome.finish == .limit)

        do {
            let czech = try await ask(engine, request(binding, [user("Odpověz česky jednou větou: Co je kůň?")]))
            #expect(!czech.text.isEmpty && !czech.text.contains("\u{FFFD}"))
        } catch LocalModelError.unsupportedLanguage {
            // The model says so itself: a limit of the locale, not a defect.
        }

        let running = Task { try await ask(engine, request(binding, [user("Write a long story about the sea.")], replyTokens: 512)) }
        try await Task.sleep(for: .seconds(2))
        running.cancel()
        let stopped = ContinuousClock.now
        await #expect(throws: CancellationError.self) { _ = try await running.value }
        #expect(ContinuousClock.now - stopped < .seconds(3))
    }
}

@Suite(.serialized)
struct LiveLocalModelTests {
    @Test(.enabled(if: LiveLocal.on("APPLE"), "Set LLMTUI_IOS_LOCAL_APPLE=1"))
    func appleSystemModel() async throws {
        guard #available(iOS 26.0, *) else { throw LocalModelError.engineUnavailable("needs iOS 26") }
        // iOS may still be starting its model service after a boot.
        for _ in 0..<60 where SystemModelAvailability.current() == .preparing { try await Task.sleep(for: .seconds(1)) }
        let state = SystemModelAvailability.current()
        print("Apple's model: \(state.title), context \(SystemModelAvailability.contextSize().map(String.init) ?? "unknown")")
        try #require(state.isUsable, "Apple's model is not usable here: \(state.title)")
        try await LiveLocal.smokeTest(SystemLanguageEngine(), binding: .appleSystem)
    }

    #if LOCAL_GGUF
    @Test(.enabled(if: LiveLocal.on("GGUF"), "Set LLMTUI_IOS_LOCAL_GGUF=1 on a device with the file installed"))
    func llamaCpp() async throws {
        let model = try await LiveLocal.installedModel()
        let engine = GGUFLanguageEngine()
        try await engine.load(model)
        print("compute backend: \(await engine.computeBackend)")
        try await LiveLocal.smokeTest(engine, binding: model.binding)
        await engine.unload()
    }
    #endif

    #if LOCAL_MLX
    @Test(.enabled(if: LiveLocal.on("MLX"), "Set LLMTUI_IOS_LOCAL_MLX=1 on a device with the pack installed"))
    func directMLX() async throws {
        let model = try await LiveLocal.installedModel()
        let engine = MLXLanguageEngine()
        try await engine.load(model)
        try await LiveLocal.smokeTest(engine, binding: model.binding)
        await engine.unload()
    }

    /// Loading, answering and unloading eight times must give the memory
    /// back each time, and must not grow from round to round.
    @Test(.enabled(if: LiveLocal.on("MEMORY"), "Set LLMTUI_IOS_LOCAL_MEMORY=1 on a device with the pack installed"))
    func unloadingFreesTheWeights() async throws {
        let model = try await LiveLocal.installedModel()
        let weights = try #require(model.entry.weights?.bytes)
        let runtime = await LocalRuntimeCoordinator(makeEngine: LocalEngines.make)
        func megabytes(_ bytes: Int?) -> Int { (bytes ?? 0) / 1_000_000 }
        let idle = try #require(LocalMemory.footprint())
        var after: [Int] = []
        for round in 1...8 {
            _ = try await runtime.run(
                LiveLocal.request(model.binding, [LiveLocal.user("Say hello.")], replyTokens: 32),
                decide: { LocalResourcePolicy.decide(LocalResourceSignals()) }, requiredHeadroom: nil, signals: { LocalResourceSignals() }, model: { model }, emit: { _ in }
            )
            let loaded = Memory.activeMemory
            #expect(loaded > weights / 3, "the weights were in memory")
            await runtime.unload()
            let left = try #require(LocalMemory.footprint())
            after.append(left)
            print("memory \(model.entry.id) round \(round): MLX \(megabytes(loaded)) MB loaded, \(megabytes(Memory.activeMemory)) MB active and \(megabytes(Memory.cacheMemory)) MB cached after unload; app \(megabytes(idle)) MB before, \(megabytes(left)) MB after")
            #expect(Memory.activeMemory < weights / 50 && Memory.cacheMemory < 40_000_000)
        }
        // The first loads also set up Metal and other one-time state. A leak
        // of the weights or the tokenizer would add up from there.
        let early = after[1...3].max()!, late = after[5...7].max()!
        #expect(late - early < 50_000_000, "memory grows with every load: \(after.map(megabytes))")
        #expect(late - idle < 300_000_000, "the app kept too much memory: \(after.map(megabytes))")
    }

    @Test(.enabled(if: LiveLocal.on("BRIDGE"), "Set LLMTUI_IOS_LOCAL_BRIDGE=1 on an iOS 27 device with the pack installed"))
    func iOS27SessionBridge() async throws {
        guard #available(iOS 27.0, *) else { throw LocalModelError.engineUnavailable("needs iOS 27") }
        let model = try await LiveLocal.installedModel()
        let engine = MLXSessionBridge()
        try await engine.load(model)
        let answer = try await LiveLocal.ask(engine, LiveLocal.request(model.binding, [LiveLocal.user("Reply only with the capital of France")]))
        #expect(answer.text.contains("Paris"), "\(answer.text)")
        await engine.unload()
    }

    /// Why the bridge is not used in the app: the session API takes one
    /// sampling mode and has no presence penalty, so the model's own
    /// recommended sampler (top-k with top-p, presence 1.5) cannot be set.
    @Test func theSessionBridgeCannotUseTheRecommendedSampler() {
        guard #available(iOS 27.0, *) else { return }
        let sampling = LocalSampling(temperature: 0.7, topP: 0.8, topK: 20, minP: 0, presencePenalty: 1.5, repeatPenalty: 1)
        let options = MLXSessionBridge.options(sampling, replyTokens: 8)
        #expect(options.samplingMode == .random(probabilityThreshold: Double(sampling.topP)))
        #expect(options.samplingMode != .random(top: sampling.topK))
        #expect(!Mirror(reflecting: options).children.contains { $0.label?.lowercased().contains("penalty") == true })
    }

    /// The pinned tokenizer and template through the app's own Swift path,
    /// against IDs from the official Python ones. Needs no weights, no GPU.
    @Test(.enabled(if: LiveLocal.tokenizerFolder != nil, "Set LLMTUI_IOS_LOCAL_TOKENIZER to a folder with each pack's tokenizer files"),
          arguments: [("ternary-bonsai-2-2b-mlx-2bit", "Bonsai", 248_046), ("lfm3-1.7b-mlx-4bit", "LFM3", 124_900), ("qwen3.5-2b-mlx-4bit", "Qwen35", 248_046)])
    func tokenIDsMatchTheOfficialTokenizer(id: String, fixtures: String, endOfTurn: Int) async throws {
        let folder = URL(filePath: try #require(LiveLocal.tokenizerFolder), directoryHint: .isDirectory).appending(path: id)
        // The real files pass the install check, and the engine can read
        // the real configuration.
        let entry = try #require(LocalModelCatalog.bundled().compatible.first { $0.id == id })
        try LocalModelStore(root: temporaryFolder()).validateContents(of: entry, in: folder)
        let config = try Data(contentsOf: folder.appending(path: "config.json"))
        switch entry.modelType {
        case "lfm3": _ = try JSONDecoder().decode(LFM3Configuration.self, from: config)
        case "qwen3_5": _ = try JSONDecoder().decode(Qwen35Configuration.self, from: config)
        default: break
        }
        let tokenizer = try await LocalTokenizerLoader().load(from: folder)
        for item in try TemplateFixtures.load(fixtures).cases {
            let tokens = try MLXLanguageEngine.render(item.prompt, instructions: item.instructions, tokenizer: tokenizer)
            #expect(tokens == item.tokens, "\(item.name)")
        }
        #expect(tokenizer.eosTokenId == endOfTurn)
        if id.hasPrefix("lfm3") {
            // What the engine itself probes before it accepts a tokenizer.
            for (text, pieces) in [(".reduce", [".reduce"]), ("line.\r\nThis", ["line", ".čĊ", "This"])] {
                #expect(tokenizer.encode(text: text, addSpecialTokens: false) == pieces.compactMap { tokenizer.convertTokenToId($0) }, "\(text)")
            }
        }
    }
    #endif
}

/// Repeatable timings, written as a JSON attachment. Compare engines only
/// between runs on the same device; see Documentation/On-Device-Testing.md.
@MainActor
@Suite(.serialized, .enabled(if: LiveLocal.performance != nil, "Set LLMTUI_IOS_LOCAL_PERF=apple, mlx or gguf"))
struct LocalPerformanceTests {
    struct Sample: Codable {
        var workload: String
        var metrics: LocalTurnMetrics
        var thermalBefore: Int
        var thermalAfter: Int
        var footprintAfterUnload: Int?
    }
    struct Report: Codable {
        var device: String
        var system: String
        var configuration: String
        var idleFootprint: Int?
        var endedEarly: String?
        var samples: [Sample] = []
        var summary: [String: [String: Double]] = [:]
    }

    @Test(.timeLimit(.minutes(20))) func measure() async throws {
        let isApple = LiveLocal.performance == "apple"
        let binding: LocalModelBinding
        let opened: LocalEngineModel?
        if isApple {
            binding = .appleSystem
            opened = nil
            try #require(SystemModelAvailability.current().isUsable, "Apple's model is not usable here")
        } else {
            let model = try await LiveLocal.installedModel()
            binding = model.binding
            opened = model
        }
        let monitor = LocalResourceMonitor()
        monitor.start()
        var system = utsname()
        uname(&system)
        let machine = withUnsafeBytes(of: &system.machine) { String(decoding: $0.prefix { $0 != 0 }, as: UTF8.self) }
        #if DEBUG
        let configuration = "Debug (not valid for comparison)"
        #else
        let configuration = "Release"
        #endif
        var report = Report(device: machine, system: UIDevice.current.systemVersion, configuration: configuration, idleFootprint: LocalMemory.footprint())

        let short = "Reply in one sentence: why is the sky blue?"
        let long = String(repeating: "The river runs past the old mill and the bridge. ", count: 90) + "Summarize this in one sentence."
        // Cold loads here are new engines in one process, with the files
        // likely in the OS cache. True cold launches are a manual step.
        let runtime = LocalRuntimeCoordinator(makeEngine: LocalEngines.make)
        var plan: [(String, String, Bool)] = Array(repeating: ("cold-load", short, true), count: 3)
        plan += Array(repeating: ("warm-short", short, false), count: 5) + Array(repeating: ("warm-long", long, false), count: 5)
        plan += Array(repeating: ("stop", "Write a long story about the sea.", false), count: 10)
        for (workload, prompt, unloadFirst) in plan {
            let before = monitor.refresh()
            guard before.thermal == .nominal || before.thermal == .fair else { report.endedEarly = "thermal state \(before.thermal.rawValue)"; break }
            if unloadFirst { await runtime.unload() }
            let freed = unloadFirst ? LocalMemory.footprint() : nil
            let request = LiveLocal.request(binding, [LiveLocal.user(prompt)], replyTokens: 128)
            let task = Task {
                try await runtime.run(
                    request, decide: { LocalResourcePolicy.decide(monitor.refresh()) }, requiredHeadroom: opened?.entry.requiredHeadroomBytes,
                    signals: { monitor.refresh() }, model: { opened }, emit: { _ in }
                )
            }
            if workload == "stop" {
                try await Task.sleep(for: .seconds(1))
                task.cancel()
                runtime.noteCancellation()
                _ = try? await task.value
            } else {
                _ = try await task.value
            }
            let metrics = try #require(runtime.lastMetrics)
            report.samples.append(Sample(workload: workload, metrics: metrics, thermalBefore: before.thermal.rawValue, thermalAfter: monitor.refresh().thermal.rawValue, footprintAfterUnload: freed))
        }
        await runtime.unload()
        for (workload, samples) in Dictionary(grouping: report.samples, by: \.workload) {
            func add(_ name: String, _ values: [Double]) {
                guard !values.isEmpty else { return }
                let sorted = values.sorted()
                report.summary["\(workload).\(name)"] = ["median": sorted[sorted.count / 2], "worst": sorted.last!]
            }
            add("load", samples.compactMap(\.metrics.load))
            add("firstText", samples.compactMap(\.metrics.firstText))
            add("total", samples.compactMap(\.metrics.total))
            add("stopToDrained", samples.compactMap(\.metrics.stopToDrained))
        }
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        let data = try encoder.encode(report)
        Attachment.record(data, named: "on-device-performance.json")
        print(String(decoding: data, as: UTF8.self))
        #expect(!report.samples.isEmpty)
    }
}
