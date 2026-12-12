import SwiftUI
import UniformTypeIdentifiers

struct PreviewSelection: Identifiable {
  let id = UUID()
  let items: [FinderItem]
  let index: Int
}
enum FinderSheet: Identifiable {
  case edit(Editor, FolderAddress, FinderItem?)
  case destination([FinderItem], Bool)
  case extract(FinderItem)
  case info(FinderItem)
  case account, settings
  case share(URL)
  case export([URL])
  var id: String {
    switch self {
    case .edit(let e, _, _): e.id.uuidString
    case .destination(_, let copy): copy ? "copy" : "move"
    case .extract(let file): "extract" + file.address.source + file.address.path
    case .info(let i): "info" + i.address.source + i.address.path
    case .account: "account"
    case .settings: "settings"
    case .share(let url): url.absoluteString
    case .export(let files): files.first?.absoluteString ?? "export"
    }
  }
}

@MainActor @Observable final class FinderWorkspace {
  let user: Profile
  let client: FinderClient
  let desktop: FinderDesktop
  let sessionID: UUID
  var isCurrent: Bool { client.sessionGeneration == sessionID && client.profile?.username == user.username }
  func checkSession() throws {
    try Task.checkCancellation()
    guard isCurrent else { throw CancellationError() }
  }
  let copies: NativeCopies
  var marks: [FinderMark] = []
  var removed: [Removed] = []
  var revision = 0
  var sheet: FinderSheet?
  var exportStatus: String?
  @ObservationIgnored private var sharedDirectory: URL?
  @ObservationIgnored private var exportTask: Task<Void, Never>?
  var preview: PreviewSelection?
  var reveal: FolderAddress?
  var importTarget: FolderAddress?
  var pickingFiles = false
  var clipboard: [FinderItem] = []
  var issue: String?
  var hidden: Bool
  var disks: [String: FinderDisk] = [:]
  var sources: [SourceScope] {
    (user.scopes ?? []).compactMap { scope in
      guard let access = rights(scope.name), access.view == true else { return nil }
      return SourceScope(name: scope.name, permissions: access)
    }
  }
  var favorites: [FinderItem] {
    marks.filter { $0.favorite == true && $0.item.entry.isFolder }.map { mark in
      if let alias = mark.alias, !alias.isEmpty {
        return FinderItem.folder(mark.item.address, title: alias)
      }
      return mark.item
    }
  }
  var usedTags: [String] { Array(Set(marks.flatMap { $0.tags ?? [] })).sorted() }
  private var markGeneration = 0
  private var trashGeneration = 0
  private var refreshingJobChanges = false
  init(user: Profile, client: FinderClient) {
    desktop = FinderDesktop(server: client.base, user: user.username)
    sessionID = client.sessionGeneration
    self.user = user
    self.client = client
    copies = NativeCopies(client)
    hidden = user.showHidden ?? false
  }
  func rights(_ source: String) -> FileRights? {
    guard let r = user.scopes?.first(where: { $0.name == source })?.permissions else { return nil }
    if disks[source]?.readOnly == true {
      return FileRights(
        view: r.view, create: false, modify: false, delete: false, download: r.download)
    }
    return r
  }
  func favorite(_ item: FinderItem) -> Bool {
    favorites.contains { $0.address == item.address }
  }
  func setFavorite(_ item: FinderItem, enabled: Bool) {
    run {
      try await self.copies.submit(
        enabled ? "pin" : "unpin",
        [["fromSource": item.address.source, "fromPath": item.address.path]])
    }
  }
  func renameShortcut(_ item: FinderItem, to alias: String) {
    run {
      try await self.copies.submit(
        "shortcut",
        [["fromSource": item.address.source, "fromPath": item.address.path, "alias": alias]])
    }
  }
  func mark(_ f: FinderItem) -> FinderMark? {
    marks.first { $0.source == f.address.source && $0.path == f.address.path }
  }
  func loadMarks(reportErrors: Bool = true) async {
    guard isCurrent && !Task.isCancelled else { return }
    markGeneration += 1
    let generation = markGeneration
    do {
      let value = try await client.library()
      if isCurrent && generation == markGeneration { marks = value }
    } catch {
      if isCurrent && reportErrors && !Task.isCancelled && generation == markGeneration {
        issue = error.localizedDescription
      }
    }
  }
  func loadTrash(reportErrors: Bool = true) async {
    guard isCurrent && !Task.isCancelled else { return }
    trashGeneration += 1
    let generation = trashGeneration
    do {
      let value = try await client.trash()
      if isCurrent && generation == trashGeneration { removed = value }
    } catch {
      if isCurrent && reportErrors && !Task.isCancelled && generation == trashGeneration {
        issue = error.localizedDescription
      }
    }
  }
  func refreshJobChanges() async {
    guard isCurrent && !Task.isCancelled else { return }
    FinderLocation.signal()
    guard !refreshingJobChanges else { return }
    refreshingJobChanges = true
    defer { refreshingJobChanges = false }
    var revision: Int
    repeat {
      revision = copies.completionRevision
      await loadTrash(reportErrors: false)
      guard !Task.isCancelled else { return }
      await loadMarks(reportErrors: false)
    } while !Task.isCancelled && revision != copies.completionRevision
  }
  func changed() async {
    guard isCurrent && !Task.isCancelled else { return }
    FinderLocation.signal()
    revision += 1
    await loadMarks()
    await loadTrash()
  }
  func run(_ operation: @escaping @MainActor () async throws -> Void) {
    Task {
      do {
        try checkSession()
        try await operation()
      } catch {
        if isCurrent && !Task.isCancelled { issue = error.localizedDescription }
      }
    }
  }
  func updateMark(_ file: FinderItem, field: String, enabled: Bool = true, tag: String = "") {
    run {
      if field == "tag" {
        try await self.setTag(tag, enabled: enabled, for: [file])
      } else {
        try await self.client.editMark(file, field: field, enabled: enabled, tag: tag)
      }
      await self.loadMarks()
    }
  }
  func setTag(_ tag: String, enabled: Bool, for items: [FinderItem]) async throws {
    try await copies.submit("tag", items.map {
      ["fromSource": $0.address.source, "fromPath": $0.address.path, "tag": tag, "enabled": enabled]
    })
  }
  func openDocument(_ file: FinderItem, in files: [FinderItem]) {
    guard isCurrent, !file.entry.isFolder, rights(file.address.source)?.view == true else { return }
    if file.archiveStem != nil {
      inspect(file, in: files)
      return
    }
    desktop.open(file, in: files.contains(where: { $0.id == file.id }) ? files : [file])
    updateMark(file, field: "opened")
  }
  func inspect(_ file: FinderItem, in files: [FinderItem]) {
    guard isCurrent, rights(file.address.source)?.view == true else { return }
    if file.archiveStem != nil && !allows([file], \.download) {
      issue = "沒有下載權限，無法預覽壓縮檔。"
      return
    }
    let sequence = files.filter { !$0.entry.isFolder && ($0.archiveStem == nil || allows([$0], \.download)) }
    guard let index = sequence.firstIndex(where: { $0.id == file.id }) else { return }
    preview = PreviewSelection(items: sequence, index: index)
  }
  func create(_ folder: FolderAddress, directory: Bool) {
    sheet = .edit(Editor(action: directory ? .newFolder : .newFile), folder, nil)
  }
  func rename(_ file: FinderItem) {
    sheet = .edit(
      Editor(action: .rename, entry: file.entry, initial: file.name), file.address.parent, file)
  }
  func edit(_ editor: Editor, folder: FolderAddress, file: FinderItem?, name: String) async throws {
    guard !name.isEmpty, name != ".", name != "..", !name.contains("/"), !name.contains("\\") else {
      throw ServiceError(status: 400, message: "請輸入單一名稱。")
    }
    if editor.action == .rename, let file {
      try await copies.waitForJob(
        copies.submit("rename", [NativeCopyTarget(file, to: folder.child(name)).payload]))
    } else {
      try await copies.waitForJob(
        copies.submit(
          editor.action == .newFolder ? "mkdir" : "create",
          [["toSource": folder.source, "toPath": folder.child(name).path]]))
    }
    try checkSession()
    reveal = folder.child(name)
    await changed()
  }
  var fileKeysAvailable: Bool { isCurrent && desktop.previewID == nil && sheet == nil && preview == nil && issue == nil && !pickingFiles }
  var transferSheetPresented: Bool { UIDevice.current.userInterfaceIdiom != .pad && copies.expanded }
  var browserKeysAvailable: Bool { fileKeysAvailable && !transferSheetPresented }
  var transferPanelCloseKey: PadKey? {
    guard UIDevice.current.userInterfaceIdiom == .pad, copies.expanded else { return nil }
    return PadKey("收起檔案工作", UIKeyCommand.inputEscape) { self.copies.hide() }
  }
  func allows(_ items: [FinderItem], _ permission: KeyPath<FileRights, Bool?>) -> Bool {
    !items.isEmpty && items.allSatisfy {
      $0.address.path != "/" && rights($0.address.source)?[keyPath: permission] == true
    }
  }
  var undoDeletionKey: PadKey {
    PadKey("還原移至回收筒", "z", .command) {
      self.copies.undoLastDeletion { self.issue = $0.localizedDescription }
    }
  }
  let itemDrops = PadItemDrops()
  func dropOperation(_ items: [FinderItem], into folder: FolderAddress) -> UIDropOperation {
    guard browserKeysAvailable, !items.isEmpty, rights(folder.source)?.create == true,
      !items.contains(where: { $0.entry.isFolder && folder.trail.contains($0.address) })
    else { return .forbidden }
    let move = items.allSatisfy { $0.address.source == folder.source }
    if move && items.allSatisfy({ $0.address.parent == folder }) { return .forbidden }
    guard
      items.allSatisfy({ item in
        let access = rights(item.address.source)
        return item.address.path != "/" && (move ? access?.modify : access?.download) == true
      })
    else { return .forbidden }
    return move ? .move : .copy
  }
  func canPaste(into folder: FolderAddress, copy: Bool) -> Bool {
    let destination = rights(folder.source)
    guard !clipboard.isEmpty, (copy ? destination?.create : destination?.modify) == true else {
      return false
    }
    return clipboard.allSatisfy { item in
      let permission = rights(item.address.source)
      return copy ? permission?.download == true : permission?.modify == true
    } && (copy || clipboard.contains { $0.address.parent != folder })
  }
  func paste(into folder: FolderAddress, copy: Bool) {
    guard canPaste(into: folder, copy: copy) else { return }
    let items = clipboard
    run {
      try await self.transfer(items, to: folder, copy: copy)
      if !copy && self.clipboard == items { self.clipboard = [] }
    }
  }
  func duplicate(_ items: [FinderItem]) {
    guard !items.isEmpty else { return }
    run { try await self.copies.enqueue(items.map { NativeCopyTarget($0, to: $0.address) }) }
  }
  func archive(_ items: [FinderItem]) {
    guard let first = items.first, allows(items, \.download), allows(items, \.create),
      items.allSatisfy({ $0.address.source == first.address.source }) else { return }
    let parent = first.address.parent
    let name = items.count == 1 ? first.name : "封存"
    run {
      try await self.copies.submit(
        "archive",
        [["fromSource": parent.source, "fromPath": first.address.path, "toSource": parent.source,
          "toPath": parent.child(name + ".zip").path, "paths": items.map(\.address.path)]],
        options: ["autoName": true])
      await self.changed()
    }
  }
  func transfer(_ items: [FinderItem], to folder: FolderAddress, copy: Bool) async throws {
    let targets = items.filter { copy || $0.address.parent != folder }.map {
      NativeCopyTarget($0, to: folder.child($0.name)).payload
    }
    if !targets.isEmpty { try await copies.submit(copy ? "copy" : "move", targets) }
  }
  func remove(_ items: [FinderItem]) {
    guard !items.isEmpty else { return }
    copies.moveToTrash(items) { self.issue = $0.localizedDescription }
  }
  func importFiles(_ urls: [URL], to folder: FolderAddress) {
    run { try await self.copies.upload(urls, to: folder) }
  }
  func pickFiles(_ folder: FolderAddress) {
    importTarget = folder
    pickingFiles = true
  }
  func toggleHidden() {
    run {
      let next = !self.hidden
      _ = try await self.client.send(
        "users", method: "PATCH", json: ["which": ["showHidden"], "data": ["showHidden": next]])
      try self.checkSession()
      self.hidden = next
      self.revision += 1
    }
  }
  func shareLink(_ item: FinderItem) {
    run {
      struct Share: Decodable { let hash: String }
      let data = try await self.client.send(
        "share", method: "POST",
        json: ["source": item.address.source, "path": item.address.path, "shareType": "normal"])
      try self.checkSession()
      let hash = try JSONDecoder().decode(Share.self, from: data).hash
      if let base = self.client.base {
        self.sheet = .share(
          base.appending(path: "public/share").appendingPathComponent(hash, isDirectory: true))
      }
    }
  }
  func canExport(_ files: [FinderItem]) -> Bool {
    !files.isEmpty
      && files.allSatisfy { !$0.entry.isFolder && rights($0.address.source)?.download == true }
  }
  func export(_ files: [FinderItem]) {
    guard exportTask == nil, canExport(files) else { return }
    exportStatus = "正在準備分享 1 / \(files.count)"
    exportTask = Task {
      let directory = FileManager.default.temporaryDirectory.appendingPathComponent(
        "FinderShare-" + UUID().uuidString)
      defer {
        exportTask = nil
        exportStatus = nil
      }
      do {
        var urls: [URL] = []
        var used = Set<String>()
        for (index, file) in files.enumerated() {
          try checkSession()
          exportStatus = "正在準備分享 \(index + 1) / \(files.count)"
          let name = ExportNames.available(file.name, used: used)
          let url = try await client.temporaryFile(
            file, forExport: true, in: directory, named: name)
          urls.append(url)
          used.insert(name.lowercased())
        }
        try checkSession()
        sharedDirectory = directory
        sheet = .export(urls)
      } catch {
        try? FileManager.default.removeItem(at: directory)
        if isCurrent && !Task.isCancelled { issue = error.localizedDescription }
      }
    }
  }
  func cancelExport() { exportTask?.cancel() }
  func finishFileShare(_ directory: URL? = nil) {
    guard let target = directory ?? sharedDirectory else { return }
    try? FileManager.default.removeItem(at: target)
    if sharedDirectory == target { sharedDirectory = nil }
  }
}
struct NativeFinderHome: View {
  let user: Profile
  @Environment(FinderClient.self) private var client
  var body: some View { SessionWorkspace(user: user, client: client).id(client.sessionGeneration) }
}
private struct SessionWorkspace: View {
  @State private var work: FinderWorkspace
  init(user: Profile, client: FinderClient) {
    _work = State(initialValue: FinderWorkspace(user: user, client: client))
  }
  var body: some View {
    NativeDesktop().environment(work)
      .accessibilityHidden(work.preview != nil)
      .modifier(
        CopyPresentation(
          copies: work.copies,
          changed: {
            work.revision += 1
            Task { await work.refreshJobChanges() }
          })
      )
      .task {
        do {
          try work.checkSession()
          let disks = try await work.client.diskInfo()
          try work.checkSession()
          work.disks = disks
        } catch {
          if work.isCurrent && !Task.isCancelled { work.issue = error.localizedDescription }
        }
        await work.loadMarks()
        await work.loadTrash()
      }
      .safeAreaInset(edge: .bottom) {
        if let status = work.exportStatus {
          HStack {
            ProgressView()
            Text(status).font(.subheadline)
            Spacer()
            Button("取消") { work.cancelExport() }
          }.padding().background(.regularMaterial)
        }
      }
      .onDisappear {
        work.cancelExport()
        work.finishFileShare()
      }
      .sheet(
        item: $work.sheet,
        onDismiss: {
          if work.sheet == nil { work.finishFileShare() }
        }
      ) { sheet in FinderSheetContent(sheet: sheet).environment(work.client).environment(work) }
      .fullScreenCover(item: $work.preview) { choice in
        NativeQuickLook(choice: choice).environment(work)
      }
      .fileImporter(
        isPresented: $work.pickingFiles, allowedContentTypes: [.item], allowsMultipleSelection: true
      ) { choice in
        let target = work.importTarget
        work.importTarget = nil
        switch choice {
        case .success(let files): if let target { work.importFiles(files, to: target) }
        case .failure(let err):
          if (err as NSError).code != NSUserCancelledError { work.issue = err.localizedDescription }
        }
      }
      .alert(
        "無法完成操作",
        isPresented: Binding(get: { work.issue != nil }, set: { if !$0 { work.issue = nil } })
      ) {
        Button("好", role: .cancel) {}
      } message: {
        Text(work.issue ?? "")
      }
  }
}
struct FinderSheetContent: View {
  let sheet: FinderSheet
  @Environment(FinderWorkspace.self) private var work
  var body: some View {
    switch sheet {
    case .edit(let spec, let folder, let file):
      EditSheet(spec, sources: work.sources.map(\.name), source: folder.source) { _, value, _ in
        try await work.edit(spec, folder: folder, file: file, name: value)
      }
    case .destination(let files, let copy):
      DestinationPicker(
        title: copy ? "複製至" : "搬移至",
        sources: work.sources.filter { $0.permissions.create == true }.map(\.name), initial: nil
      ) { folder in
        try await work.transfer(files, to: folder, copy: copy)
      }
    case .extract(let file): ArchiveDestination(file: file)
    case .info(let item): ItemInfo(item: item)
    case .account: NativeAccountsView().environment(work.client).environment(work)
    case .settings: NativeSettingsView().environment(work.client).environment(work)
    case .share(let url): ShareActivity(items: [url])
    case .export(let urls):
      ShareActivity(items: urls) {
        if let directory = urls.first?.deletingLastPathComponent() {
          work.finishFileShare(directory)
        }
      }
    }
  }
}
struct ShareActivity: UIViewControllerRepresentable {
  let items: [Any]
  var completed: () -> Void = {}
  func makeUIViewController(context: Context) -> UIActivityViewController {
    let controller = UIActivityViewController(activityItems: items, applicationActivities: nil)
    controller.completionWithItemsHandler = { _, _, _, _ in completed() }
    return controller
  }
  func updateUIViewController(_ controller: UIActivityViewController, context: Context) {}
}
struct DestinationPicker: View {
  let title: String, sources: [String], initial: FolderAddress?
  let perform: (FolderAddress) async throws -> Void
  @Environment(FinderClient.self) private var client
  @Environment(\.dismiss) private var dismiss
  @State private var folder: FolderAddress?
  @State private var entries: [FinderItem] = []
  @State private var error = ""
  @State private var busy = false
  var body: some View {
    NavigationStack {
      List {
        if let folder {
          Button {
            self.folder = folder.path == "/" ? nil : folder.parent
          } label: {
            Label("上一層", systemImage: "chevron.backward")
          }
          Text(folder.source + folder.path).font(.footnote).foregroundStyle(.secondary)
          ForEach(entries) { f in
            Button {
              self.folder = f.address
            } label: {
              Label(f.name, systemImage: "folder")
            }
          }
        } else {
          ForEach(sources, id: \.self) { s in
            Button {
              folder = FolderAddress(source: s, path: "/")
            } label: {
              Label(s, systemImage: "externaldrive")
            }
          }
        }
        if !error.isEmpty { Text(error).foregroundStyle(.red) }
      }.navigationTitle(title).navigationBarTitleDisplayMode(.inline)
        .toolbar {
          ToolbarItem(placement: .cancellationAction) { Button("取消") { dismiss() }.disabled(busy) }
          ToolbarItem(placement: .confirmationAction) {
            Button("選擇此位置") {
              guard let folder else { return }
              busy = true
              Task {
                defer { busy = false }
                do {
                  try await perform(folder)
                  dismiss()
                } catch { self.error = error.localizedDescription }
              }
            }.disabled(folder == nil || busy)
          }
        }
    }.onAppear { folder = initial }
      .task(id: folder) {
        entries = []
        error = ""
        guard let folder else { return }
        do {
          let sessionID = client.sessionGeneration
          let files = try await client.contents(folder)
          try Task.checkCancellation()
          guard client.sessionGeneration == sessionID else { return }
          entries = files.filter(\.entry.isFolder)
        } catch { if !Task.isCancelled { self.error = error.localizedDescription } }
      }
  }
}
