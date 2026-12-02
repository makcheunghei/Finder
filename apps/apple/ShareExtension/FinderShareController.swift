import FileProvider
import SwiftUI
import UniformTypeIdentifiers

final class FinderShareController: UIViewController {
  private let staging = FileManager.default.temporaryDirectory.appendingPathComponent(
    UUID().uuidString)
  private var host: UIHostingController<ShareDestination>?
  override func viewDidLoad() {
    super.viewDidLoad()
    guard let context = extensionContext else { return }
    let root = ShareDestination(context: context, staging: staging)
    let host = UIHostingController(rootView: root)
    self.host = host
    addChild(host)
    host.view.frame = view.bounds
    host.view.autoresizingMask = [.flexibleWidth, .flexibleHeight]
    view.addSubview(host.view)
    host.didMove(toParent: self)
  }
  deinit { try? FileManager.default.removeItem(at: staging) }
}

private enum IncomingFiles {
  static func copy(_ provider: NSItemProvider, into folder: URL, used: Set<String>) async throws
    -> URL
  {
    let types = provider.registeredTypeIdentifiers
    guard
      let type = types.first(where: {
        $0 != UTType.fileURL.identifier && UTType($0)?.conforms(to: .data) == true
      })
        ?? types.first(where: { $0 == UTType.fileURL.identifier }) ?? types.first
    else { throw CocoaError(.fileReadUnknown) }
    func stage(_ url: URL) throws -> URL {
      let accessed = url.startAccessingSecurityScopedResource()
      defer { if accessed { url.stopAccessingSecurityScopedResource() } }
      var name =
        provider.suggestedName.flatMap { ExportNames.valid($0) ? $0 : nil } ?? url.lastPathComponent
      if (name as NSString).pathExtension.isEmpty,
        let ext = UTType(type)?.preferredFilenameExtension
      {
        name += "." + ext
      }
      guard url.isFileURL, ExportNames.valid(name) else {
        throw CocoaError(.fileReadInvalidFileName)
      }
      let target = folder.appendingPathComponent(ExportNames.available(name, used: used))
      try FileManager.default.copyItem(at: url, to: target)
      return target
    }
    if type == UTType.fileURL.identifier {
      return try await withCheckedThrowingContinuation { continuation in
        provider.loadItem(forTypeIdentifier: type, options: nil) { value, error in
          do {
            if let error { throw error }
            let url =
              (value as? URL)
              ?? (value as? Data).flatMap { URL(dataRepresentation: $0, relativeTo: nil) }
            guard let url else { throw CocoaError(.fileReadUnknown) }
            continuation.resume(returning: try stage(url))
          } catch { continuation.resume(throwing: error) }
        }
      }
    }
    return try await withCheckedThrowingContinuation { continuation in
      provider.loadFileRepresentation(forTypeIdentifier: type) { url, error in
        do {
          if let error { throw error }
          guard let url else { throw CocoaError(.fileReadUnknown) }
          // The item provider releases its temporary URL when this callback returns.
          continuation.resume(returning: try stage(url))
        } catch { continuation.resume(throwing: error) }
      }
    }
  }
}

private struct ShareDestination: View {
  let context: NSExtensionContext, staging: URL
  @State private var service: SystemFileService?
  @State private var inputs: [UploadSource] = []
  @State private var count = 0
  @State private var sources: [SourceScope] = []
  @State private var folder: RemoteFolder?
  @State private var children: [Entry] = []
  @State private var requestIDs: [RemoteFolder: String] = [:]
  @State private var ready = false
  @State private var saving = false
  @State private var loading = true
  @State private var problem = ""
  @State private var loaded: RemoteFolder?
  @State private var transferred: Int64 = 0
  @State private var total: Int64 = 0
  var body: some View {
    NavigationStack {
      List {
        if !problem.isEmpty { Text(problem).foregroundStyle(.red) }
        if let folder {
          Button("上一層") { self.folder = folder.path == "/" ? nil : folder.parent }
          Section(folder.source + folder.path) {
            if !loading && children.isEmpty && problem.isEmpty {
              Text("這裏沒有子資料夾").foregroundStyle(.secondary)
            }
            ForEach(children) { child in
              Button {
                self.folder = folder.child(child.name)
              } label: {
                Label(child.name, systemImage: "folder")
              }
            }
          }
        } else {
          ForEach(sources) { source in
            Button {
              folder = .init(source: source.name, path: "/")
            } label: {
              Label(source.name, systemImage: "externaldrive")
            }
          }
        }
        if saving {
          ProgressView(value: Double(transferred), total: Double(max(total, 1))) {
            Text("正在儲存 \(count) 個項目")
          }
        } else if loading || (!ready && problem.isEmpty) {
          ProgressView()
        }
      }
      .disabled(saving)
      .navigationTitle("儲存到 Finder")
      .toolbar {
        ToolbarItem(placement: .cancellationAction) {
          Button("取消") { context.cancelRequest(withError: CocoaError(.userCancelled)) }.disabled(
            saving)
        }
        ToolbarItem(placement: .confirmationAction) {
          Button("儲存") { Task { await save() } }.disabled(
            saving || !ready || folder == nil || loaded != folder)
        }
      }
    }
    .task { await prepare() }
    .task(id: folder) {
      loaded = nil
      children = []
      guard let folder, let service else { return }
      loading = true
      problem = ""
      do {
        let entries = try await service.list(folder)
        try Task.checkCancellation()
        guard self.folder == folder else { return }
        children = entries.filter(\.isFolder).sorted {
          $0.name.localizedStandardCompare($1.name) == .orderedAscending
        }
        loaded = folder
      } catch { if !Task.isCancelled { problem = error.localizedDescription } }
      if !Task.isCancelled { loading = false }
    }
  }
  @MainActor private func prepare() async {
    defer { loading = false }
    do {
      guard let account = ProviderAccount.current else {
        throw ServiceError(status: 401, message: "請先打開 Finder 並登入。")
      }
      let remote = SystemFileService(account)
      service = remote
      sources = try await remote.scopes().filter { $0.permissions.create == true }
      guard !sources.isEmpty else { throw ServiceError(status: 403, message: "此帳戶沒有可寫入的位置。") }
      let providers = (context.inputItems as? [NSExtensionItem] ?? []).flatMap {
        $0.attachments ?? []
      }
      guard !providers.isEmpty else { throw CocoaError(.fileReadNoSuchFile) }
      try FileManager.default.createDirectory(at: staging, withIntermediateDirectories: true)
      var staged: [URL] = []
      var names = Set<String>()
      for provider in providers {
        let url = try await IncomingFiles.copy(provider, into: staging, used: names)
        staged.append(url)
        names.insert(url.lastPathComponent.lowercased())
      }
      inputs = try FinderUpload.localInputs(staged)
      count = staged.count
      total = inputs.reduce(0) { $0 + $1.size }
      ready = true
    } catch { problem = error.localizedDescription }
  }
  @MainActor private func save() async {
    guard let folder, let service, !saving, ready, loaded == folder else { return }
    saving = true
    transferred = 0
    problem = ""
    defer { saving = false }
    do {
      let id = requestIDs[folder] ?? UUID().uuidString
      requestIDs[folder] = id
      try await service.upload(inputs, into: folder, requestID: id) { bytes in
        Task { @MainActor in transferred += bytes }
      }
      if let manager = NSFileProviderManager(
        for: NSFileProviderDomain(identifier: service.account.identifier, displayName: "Finder"))
      {
        try? await manager.signalEnumerator(for: .workingSet)
      }
      context.completeRequest(returningItems: nil)
    } catch { problem = error.localizedDescription }
  }
}
