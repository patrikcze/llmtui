import Foundation

/// One downloadable model, pinned to an immutable repository revision with
/// the exact size and SHA-256 of every file. Entries are compiled into the
/// app: nothing at install time can add a file, a hash or a source.
nonisolated struct LocalCatalogEntry: Codable, Equatable, Identifiable, Sendable {
    struct File: Codable, Equatable, Sendable {
        let path: String
        let bytes: Int
        let sha256: String
    }

    let id: String
    let displayName: String
    let summary: String
    let backend: LocalBackend
    let repository: String
    let revision: String
    let modelType: String
    let architecture: String
    let template: String
    let weightsFile: String
    let license: String
    let notice: String
    let engineRequirement: String
    let capabilities: [String]
    /// Device classes with recorded measurements. Empty means unverified:
    /// the app marks the model experimental.
    let testedProfiles: [String]
    /// Memory that must be free before loading. A conservative allowance,
    /// not a measurement, until `testedProfiles` has entries.
    let requiredHeadroomBytes: Int
    /// The publisher's settings for text replies without thinking.
    let sampling: LocalSampling
    /// License texts bundled with the app, in display order.
    let licenseTexts: [String]
    let files: [File]

    var totalBytes: Int { files.reduce(0) { $0 + $1.bytes } }
    var weights: File? { files.first { $0.path == weightsFile } }
    /// The app-chosen folder name; never derived from downloaded data.
    var directoryName: String { "\(id)-\(revision.prefix(12))" }

    var binding: LocalModelBinding {
        LocalModelBinding(backend: backend, modelID: id, displayName: displayName, revision: revision, digest: weights?.sha256)
    }

    func url(for file: File) -> URL? {
        URL(string: "https://huggingface.co/\(repository)/resolve/\(revision)/\(file.path)")
    }

    /// Rejects an entry that could write outside its folder or skip a check.
    /// The catalog is ours, so a failure here is a mistake made in review.
    var problem: String? {
        let safe = CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyz0123456789-_.")
        let hex = CharacterSet(charactersIn: "0123456789abcdef")
        guard !id.isEmpty, id.unicodeScalars.allSatisfy(safe.contains), !id.hasPrefix(".") else { return "unsafe ID" }
        guard revision.count == 40, revision.unicodeScalars.allSatisfy(hex.contains) else { return "revision is not a full commit" }
        guard !files.isEmpty, Set(files.map(\.path)).count == files.count, weights != nil else { return "file list" }
        for file in files {
            guard !file.path.isEmpty, !file.path.hasPrefix("."), !file.path.contains("/"), !file.path.contains("\\") else { return "unsafe path" }
            guard file.bytes > 0, file.sha256.count == 64, file.sha256.unicodeScalars.allSatisfy(hex.contains) else { return "size or hash of \(file.path)" }
            guard url(for: file)?.scheme == "https" else { return "source of \(file.path)" }
        }
        return nil
    }
}

nonisolated struct LocalModelCatalog: Codable, Equatable, Sendable {
    let version: Int
    let entries: [LocalCatalogEntry]

    static let supportedVersion = 1

    /// The catalog in the app bundle. Fails closed: an unreadable catalog or
    /// a bad entry offers nothing rather than something unchecked.
    static func bundled(_ bundle: Bundle = .main) -> LocalModelCatalog {
        guard let url = bundle.url(forResource: "LocalModelCatalog", withExtension: "json"),
              let data = try? Data(contentsOf: url),
              let catalog = try? JSONDecoder().decode(LocalModelCatalog.self, from: data),
              catalog.version == supportedVersion
        else { return LocalModelCatalog(version: supportedVersion, entries: []) }
        return LocalModelCatalog(version: catalog.version, entries: catalog.entries.filter { $0.problem == nil })
    }

    func entry(for binding: LocalModelBinding) -> LocalCatalogEntry? {
        entries.first { $0.binding == binding }
    }

    /// The entries the engine linked into this build can run.
    var compatible: [LocalCatalogEntry] {
        entries.filter { $0.backend == LocalBuild.downloadedBackend }
    }
}

/// Which downloaded-model engine this build links. Exactly one: the app
/// target links MLX, the separate comparison target links llama.cpp.
nonisolated enum LocalBuild {
    #if LOCAL_GGUF
    static let downloadedBackend: LocalBackend = .gguf
    #else
    static let downloadedBackend: LocalBackend = .mlx
    #endif

    /// Why this build cannot run downloaded models here, or nil.
    static var downloadedUnavailable: String? {
        #if LOCAL_GGUF
        return nil
        #elseif targetEnvironment(simulator)
        return "MLX needs a physical device: the Simulator has no compatible GPU."
        #else
        return nil
        #endif
    }
}
