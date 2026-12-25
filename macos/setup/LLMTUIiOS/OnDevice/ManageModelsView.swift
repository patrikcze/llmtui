import SwiftUI
import UniformTypeIdentifiers

/// Apple's model and the downloadable ones: state, storage, install and
/// removal. Reached from Providers and from a chat's model menu.
struct ManageModelsScreen: View {
    let model: MobileAppModel
    @State private var importing = false
    @State private var deleting: LocalCatalogEntry?
    @State private var licensed: LocalCatalogEntry?

    private var manager: LocalModelManager { model.localModels }

    var body: some View {
        List {
            Section {
                AppleModelRow(model: model)
            } header: {
                Text("Apple")
            }
            downloadedSection
            if manager.experimentalEnabled {
                Section {
                    Toggle("Download over Cellular", isOn: Binding(get: { manager.allowsCellular }, set: { manager.allowsCellular = $0 }))
                    LabeledContent("Available Space", value: manager.freeBytes().map { $0.formatted(.byteCount(style: .file)) } ?? "Unknown")
                } header: {
                    Text("Storage")
                } footer: {
                    Text("Downloads come from huggingface.co and use Wi-Fi unless you allow cellular. They pause when you leave the app and continue when you return. Models are not included in backups.")
                }
            }
            Section {
                Text(LocalCapabilities.summary + " Messages, replies and history stay on this device.")
                    .font(.footnote)
                    .foregroundStyle(.secondary)
            }
        }
        .themedBackground()
        .navigationTitle("On This Device")
        .navigationBarTitleDisplayMode(.inline)
        .onAppear { model.startLocalSupport() }
        .fileImporter(isPresented: $importing, allowedContentTypes: Self.importTypes) { result in
            switch result {
            case .success(let url): manager.importModel(from: url)
            case .failure(let error): manager.importError = error.localizedDescription
            }
        }
        .alert("Models", isPresented: Binding(get: { manager.importError != nil }, set: { if !$0 { manager.importError = nil } })) {
            Button("OK") { manager.importError = nil }
        } message: {
            Text(manager.importError ?? "")
        }
        .confirmationDialog("Delete this model?", isPresented: Binding(get: { deleting != nil }, set: { if !$0 { deleting = nil } }), titleVisibility: .visible) {
            Button("Delete Model", role: .destructive) {
                if let entry = deleting { Task { await manager.delete(entry) } }
                deleting = nil
            }
        } message: {
            Text("Frees \(deleting?.totalBytes.formatted(.byteCount(style: .file)) ?? "its space"). Your chats stay on this device, and you can download the model again.")
        }
        .sheet(item: $licensed) { ModelLicenseView(entry: $0) }
    }

    private static var importTypes: [UTType] {
        LocalBuild.downloadedBackend == .gguf ? [UTType(filenameExtension: "gguf") ?? .data, .data] : [.folder]
    }

    private var downloadedSection: some View {
        Section {
            Toggle("Downloaded Models", isOn: Binding(get: { manager.experimentalEnabled }, set: { manager.experimentalEnabled = $0 }))
                .accessibilityHint("Experimental. Lets you download a model to this device.")
            if manager.experimentalEnabled {
                if let reason = LocalBuild.downloadedUnavailable {
                    Label(reason, systemImage: "exclamationmark.triangle")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
                ForEach(manager.catalog.compatible) { entry in
                    DownloadedModelRow(entry: entry, model: model, onDelete: { deleting = entry }, onLicense: { licensed = entry })
                }
                Button("Import from Files", systemImage: "folder") { importing = true }
            }
        } header: {
            Text("Downloaded (Experimental)")
        } footer: {
            Text(manager.experimentalEnabled
                ? "Speed, heat and battery use are not yet measured on this device class. To import, choose the model's \(LocalBuild.downloadedBackend == .gguf ? "GGUF file" : "folder"). A file kept in iCloud is fetched first. The app copies and checks it, so you can remove the original afterwards."
                : "Off by default because speed, heat and battery use are not yet measured. Turning this on downloads nothing by itself.")
        }
    }
}

private struct AppleModelRow: View {
    let model: MobileAppModel

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(alignment: .top, spacing: 12) {
                IconTile(systemName: "apple.logo", tint: Theme.accent, size: 40)
                VStack(alignment: .leading, spacing: 3) {
                    Text(LocalModelBinding.appleSystem.displayName).font(.headline)
                    Text(model.systemModel.title)
                        .font(.subheadline)
                        .foregroundStyle(model.systemModel.isUsable ? Theme.success : Theme.warning)
                    Text(model.systemModel.detail)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
            }
            if model.systemModel.isUsable {
                UseModelButton(binding: .appleSystem, model: model)
            }
        }
        .padding(.vertical, 4)
    }
}

private struct UseModelButton: View {
    let binding: LocalModelBinding
    let model: MobileAppModel

    var body: some View {
        if model.currentLocalBinding == binding {
            Label("Selected", systemImage: "checkmark.circle.fill")
                .font(.subheadline.weight(.semibold))
                .foregroundStyle(Theme.success)
        } else {
            Button("Use This Model") { model.selectLocalModel(binding) }
                .buttonStyle(.bordered)
                .disabled(model.isGenerating)
        }
    }
}

private struct DownloadedModelRow: View {
    let entry: LocalCatalogEntry
    let model: MobileAppModel
    let onDelete: () -> Void
    let onLicense: () -> Void

    private var manager: LocalModelManager { model.localModels }
    private var state: LocalInstallState { manager.state(of: entry) }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(alignment: .top, spacing: 12) {
                IconTile(systemName: "shippingbox", tint: Theme.accent, size: 40)
                VStack(alignment: .leading, spacing: 3) {
                    Text(entry.displayName).font(.headline)
                    Text(entry.summary).font(.footnote).foregroundStyle(.secondary)
                    Text("\(entry.totalBytes.formatted(.byteCount(style: .file))) · \(entry.backend.title) · \(entry.license)")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                    Text("huggingface.co/\(entry.repository)")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                }
            }
            status
            if let note = manager.notes[entry.id] {
                Text(note).font(.footnote).foregroundStyle(.secondary)
            }
            // Wraps to a column at large text sizes.
            ViewThatFits(in: .horizontal) {
                HStack(spacing: 10) { actions }
                VStack(alignment: .leading, spacing: 10) { actions }
            }
            .buttonStyle(.bordered)
        }
        .padding(.vertical, 4)
    }

    @ViewBuilder private var status: some View {
        switch state {
        case .available: EmptyView()
        case .transferring(let done, let total): progress("Copying to this device", done, total)
        case .verifying(let done, let total): progress("Checking", done, total)
        case .paused(let reason): label(reason, "pause.circle", Theme.warning)
        case .installed: label(memoryState, "checkmark.circle", Theme.success)
        case .deleting: label("Deleting", "trash", .secondary)
        case .incompatible(let reason): label(reason, "nosign", .secondary)
        case .damaged(let reason), .failed(let reason): label(reason, "exclamationmark.triangle", Theme.danger)
        }
    }

    /// Files on disk, weights in memory and a running reply are different
    /// things, so each is named.
    private var memoryState: String {
        if model.localRuntime.inUse == entry.binding { return "Downloaded, in use" }
        if model.localRuntime.resident == entry.binding { return "Downloaded, loaded in memory" }
        return "Downloaded, not loaded"
    }

    private func label(_ text: String, _ symbol: String, _ tint: Color) -> some View {
        Label(text, systemImage: symbol).font(.footnote).foregroundStyle(tint)
    }

    private func progress(_ title: String, _ done: Int, _ total: Int) -> some View {
        ProgressView(value: Double(min(done, total)), total: Double(max(total, 1))) {
            Text(title).font(.footnote)
        } currentValueLabel: {
            Text("\(done.formatted(.byteCount(style: .file))) of \(total.formatted(.byteCount(style: .file)))").font(.caption).monospacedDigit()
        }
        .accessibilityLabel("\(title) \(entry.displayName)")
    }

    @ViewBuilder private var actions: some View {
        switch state {
        case .available, .incompatible:
            Button("Download") { manager.download(entry) }
                .disabled(entry.backend != LocalBuild.downloadedBackend)
        case .failed:
            Button("Try Again") { manager.download(entry) }
            Button("Discard", role: .destructive) { Task { await manager.discard(entry) } }
        case .paused:
            Button("Resume") { manager.download(entry) }
            Button("Discard", role: .destructive) { Task { await manager.discard(entry) } }
        case .transferring, .verifying:
            Button("Pause") { manager.pause(entry) }
            Button("Cancel", role: .destructive) { Task { await manager.discard(entry) } }
        case .installed:
            UseModelButton(binding: entry.binding, model: model)
            if model.localRuntime.resident == entry.binding, model.localRuntime.inUse == nil {
                Button("Unload") { Task { await model.localRuntime.unload() } }
            }
            Button("Delete", role: .destructive, action: onDelete)
        case .damaged:
            Button("Delete", role: .destructive, action: onDelete)
        case .deleting: EmptyView()
        }
        Button("License", action: onLicense)
    }
}

private struct ModelLicenseView: View {
    let entry: LocalCatalogEntry
    @Environment(\.dismiss) private var dismiss

    private var text: String {
        entry.licenseTexts.compactMap { name in
            Bundle.main.url(forResource: name, withExtension: "txt").flatMap { try? String(contentsOf: $0, encoding: .utf8) }
        }.joined(separator: "\n\n")
    }

    var body: some View {
        NavigationStack {
            ScrollView {
                Text(text).font(.footnote).textSelection(.enabled).padding()
            }
            .navigationTitle("Model License")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar { Button("Done") { dismiss() } }
        }
    }
}

// MARK: - Chat pieces

/// The chat's model choice: this device first, then the servers.
struct ProviderMenu: View {
    let model: MobileAppModel
    @State private var managing = false

    var body: some View {
        Menu {
            Section("On This Device") {
                if model.systemModel.isUsable || model.currentLocalBinding == .appleSystem {
                    choice(LocalModelBinding.appleSystem.displayName, selected: model.currentLocalBinding == .appleSystem) {
                        model.selectLocalModel(.appleSystem)
                    }
                    .disabled(!model.systemModel.isUsable)
                } else {
                    Button {} label: {
                        Text("Apple Intelligence")
                        Text(model.systemModel.title)
                    }
                    .disabled(true)
                }
                if model.localModels.experimentalEnabled {
                    ForEach(model.localModels.installedEntries) { entry in
                        choice(entry.displayName, selected: model.currentLocalBinding == entry.binding) { model.selectLocalModel(entry.binding) }
                    }
                }
                Button("Manage Models", systemImage: "square.and.arrow.down.on.square") { managing = true }
            }
            Section("Servers") {
                ForEach(model.profiles) { profile in
                    choice(profile.name, selected: model.currentLocalBinding == nil && profile.id == model.activeProfileID) {
                        model.selectProfile(profile.id)
                    }
                }
                if model.profiles.isEmpty { Text("No servers. Add one in Providers.") }
            }
        } label: {
            Label(title, systemImage: model.currentLocalBinding == nil ? "server.rack" : "iphone")
                .lineLimit(1)
        }
        .accessibilityLabel("Model")
        .accessibilityValue(model.currentLocalBinding == nil ? title : "\(title), on this device")
        .disabled(model.isGenerating)
        .onAppear {
            model.localModels.refresh()
            model.refreshSystemModel()
        }
        .sheet(isPresented: $managing) {
            NavigationStack {
                ManageModelsScreen(model: model)
                    .toolbar { Button("Done") { managing = false } }
            }
        }
    }

    private var title: String { model.currentLocalBinding?.displayName ?? model.activeProfile?.name ?? "Choose Model" }

    @ViewBuilder private func choice(_ name: String, selected: Bool, action: @escaping () -> Void) -> some View {
        Button(action: action) {
            if selected { Label(name, systemImage: "checkmark") } else { Text(name) }
        }
    }
}

/// Above the message field of an on-device chat: where it runs, and why it
/// cannot if so.
struct LocalChatIndicator: View {
    let binding: LocalModelBinding
    let model: MobileAppModel

    var body: some View {
        let problem = model.localUnavailableReason(binding)
        Label {
            Text(problem ?? status)
                .font(.caption)
                .fixedSize(horizontal: false, vertical: true)
        } icon: {
            Image(systemName: problem == nil ? "iphone" : "exclamationmark.triangle")
        }
        .foregroundStyle(problem == nil ? AnyShapeStyle(.secondary) : AnyShapeStyle(Theme.warning))
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
        .accessibilityIdentifier("local-chat-indicator")
    }

    private var status: String {
        let phase = switch model.localRuntime.phase {
        case .loading: "Loading the model"
        case .draining where model.isGenerating: "Stopping"
        default: "Text only, stays on this device"
        }
        return "\(binding.displayName) \u{00B7} \(phase)"
    }
}

/// Under an on-device reply: how it ended, and an explicit retry.
struct LocalReplyFooter: View {
    let message: MobileChatMessage
    let model: MobileAppModel?

    var body: some View {
        if let turns = message.localTrimmedTurns, turns > 0 {
            Text("\(turns) earlier \(turns == 1 ? "exchange was" : "exchanges were") left out to fit the on-device model.")
                .font(.caption)
                .foregroundStyle(.secondary)
        }
        if let end = message.localEnd {
            Label(end.label, systemImage: end.isInterruption ? "exclamationmark.circle" : "text.badge.checkmark")
                .font(.caption)
                .foregroundStyle(end.isInterruption ? AnyShapeStyle(Theme.warning) : AnyShapeStyle(.secondary))
            if let model, model.canRetryLocalReply(message) {
                Button("Try Again", systemImage: "arrow.clockwise") { model.retryLocalReply(message.id) }
                    .font(.caption.weight(.semibold))
                    .buttonStyle(.bordered)
            }
        }
    }
}
