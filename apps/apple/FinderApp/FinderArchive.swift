import SwiftUI

extension Entry {
  var archiveStem: String? {
    guard !isFolder else { return nil }
    let lower = name.lowercased()
    guard let suffix = [".tar.gz", ".zip", ".rar", ".7z", ".tar", ".tgz"].first(where: lower.hasSuffix)
    else { return nil }
    let stem = String(name.dropLast(suffix.count)).trimmingCharacters(in: .whitespacesAndNewlines)
    guard !stem.isEmpty, stem != ".", stem != "..", !stem.contains("/"), !stem.contains("\\"),
      stem.rangeOfCharacter(from: .controlCharacters) == nil
    else { return "封存" }
    return stem
  }
}

struct ArchiveListing: Decodable {
  struct Member: Decodable {
    let path: String
    let directory: Bool
    let size: Int64
    var name: String { (path as NSString).lastPathComponent }
    var parent: String { (path as NSString).deletingLastPathComponent }
  }

  let format: String
  var entries: [Member]
  let totalSize: Int64

  static func decode(_ data: Data) async throws -> Self {
    var listing = try JSONDecoder().decode(Self.self, from: data)
    try Task.checkCancellation()
    listing.entries.sort { a, b in
      if a.directory != b.directory { return a.directory }
      let comparison = a.name.localizedStandardCompare(b.name)
      return comparison == .orderedSame ? a.path < b.path : comparison == .orderedAscending
    }
    return listing
  }

  func members(in folder: String, matching query: String) -> [Member] {
    let term = query.trimmingCharacters(in: .whitespacesAndNewlines)
    return entries.filter { term.isEmpty ? $0.parent == folder : $0.path.localizedStandardContains(term) }
  }
}

extension FinderWorkspace {
  var extractionSources: [String] { sources.filter { $0.permissions.create == true }.map(\.name) }

  // A nil destination requests a new, automatically named sibling of the archive.
  func extract(_ file: FinderItem, into existing: FolderAddress? = nil) async throws {
    try checkSession()
    guard let stem = file.archiveStem, allows([file], \.download) else {
      throw ServiceError(status: 403, message: "無法讀取這個壓縮檔。")
    }
    let target = existing ?? file.address.parent.child(stem)
    guard extractionSources.contains(target.source) else {
      throw ServiceError(status: 403, message: "沒有權限在此位置新增檔案。")
    }
    var item: [String: Any] = NativeCopyTarget(file, to: target).payload
    item["directory"] = true
    if existing != nil { item["existingDirectory"] = true }
    try await copies.submit("extract", [item], options: existing == nil ? ["autoName": true] : [:])
  }
}

struct ArchiveDestination: View {
  let file: FinderItem
  var submitted: () -> Void = {}
  @Environment(FinderWorkspace.self) private var work

  var body: some View {
    let sources = work.extractionSources
    DestinationPicker(
      title: "解壓縮至", sources: sources,
      initial: sources.contains(file.address.source) ? file.address.parent : nil
    ) { folder in
      try await work.extract(file, into: folder)
      submitted()
    }
  }
}

struct ArchivePreview: View {
  let file: FinderItem
  let stem: String
  let step: (Int) -> Void
  @Environment(FinderWorkspace.self) private var work
  @Environment(\.dismiss) private var dismiss
  @State private var listing: ArchiveListing?
  @State private var loadError: String?
  @State private var attempt = 0
  @State private var folder = ""
  @State private var query = ""
  @State private var choosing = false
  @State private var submitted = false
  @State private var submitting = false
  @State private var issue: String?
  @FocusState private var searching: Bool

  var body: some View {
    GeometryReader { proxy in
      let compact = proxy.size.width < 540
      let short = proxy.size.height <= 360
      let inset: CGFloat = short || compact ? 12 : 20
      VStack(spacing: short ? 6 : 12) {
        header
        navigation(compact: compact)
        contents
        actions(stacked: compact && !short, short: short)
          .padding(.top, 4)
      }
      .padding(inset)
      .frame(width: min(680, max(0, proxy.size.width - 2 * inset)),
             height: min(560, max(0, proxy.size.height - 2 * inset)))
      .background(Color(red: 37/255, green: 37/255, blue: 39/255), in: RoundedRectangle(cornerRadius: 22))
      .overlay(RoundedRectangle(cornerRadius: 22).strokeBorder(.white.opacity(0.14)))
      .shadow(color: .black.opacity(0.32), radius: 30, y: 12)
      .frame(maxWidth: .infinity, maxHeight: .infinity)
    }
    .background(.black.opacity(0.4), ignoresSafeAreaEdges: .all)
    .ignoresSafeArea(.container, edges: .vertical)
    .environment(\.colorScheme, .dark)
    .buttonStyle(.plain)
    .task(id: attempt) { await load() }
    .task { work.updateMark(file, field: "opened") }
    .padKeys(active: !choosing && !submitting && issue == nil && !searching) {
      [PadKey("關閉預覽", UIKeyCommand.inputEscape) { dismiss() },
       PadKey("關閉預覽", " ") { dismiss() },
       PadKey("上一個檔案", UIKeyCommand.inputLeftArrow) { step(-1) },
       PadKey("下一個檔案", UIKeyCommand.inputRightArrow) { step(1) }]
    }
    .sheet(isPresented: $choosing, onDismiss: { if submitted { dismiss() } }) {
      ArchiveDestination(file: file) { submitted = true }
    }
    .alert("無法解壓縮", isPresented: Binding(get: { issue != nil }, set: { if !$0 { issue = nil } })) {
      Button("好") {}
    } message: { Text(issue ?? "") }
  }

  private var header: some View {
    HStack(spacing: 10) {
      NativeFileIcon(item: file, size: 32)
      VStack(alignment: .leading, spacing: 2) {
        Text(file.name).font(.system(size: 18, weight: .semibold)).truncationMode(.middle)
        Group {
          if let listing {
            Text("\(listing.format.uppercased()) · \(listing.entries.count) 個項目 · \(NativeCopyJob.bytes(listing.totalSize))")
              .accessibilityIdentifier("archiveSummary")
          } else {
            Text(loadError == nil ? "正在讀取壓縮檔…" : "無法預覽")
          }
        }.font(.system(size: 13)).foregroundStyle(.secondary).minimumScaleFactor(0.8)
      }.lineLimit(1)
      Spacer(minLength: 0)
      Button { dismiss() } label: {
        Image(systemName: "xmark").font(.system(size: 14, weight: .semibold))
          .frame(width: 32, height: 32).background(.white.opacity(0.09), in: Circle())
      }.accessibilityLabel("關閉預覽").accessibilityIdentifier("archiveClose").disabled(submitting)
    }.frame(height: 44)
  }

  private func navigation(compact: Bool) -> some View {
    HStack(spacing: 8) {
      Button {
        folder = (folder as NSString).deletingLastPathComponent
        query = ""
        searching = false
      } label: {
        Image(systemName: "chevron.backward").frame(width: 32, height: 32)
          .background(.white.opacity(0.09), in: Circle())
      }.disabled(folder.isEmpty).accessibilityLabel("上一層").accessibilityIdentifier("archiveBack")
      Text(folder.isEmpty ? "壓縮檔內容" : (folder as NSString).lastPathComponent)
        .font(.system(size: 15, weight: .semibold)).lineLimit(1)
        .frame(maxWidth: .infinity, alignment: .leading)
      HStack(spacing: 6) {
        Image(systemName: "magnifyingglass").foregroundStyle(.secondary)
        TextField("搜尋壓縮檔", text: $query).focused($searching)
          .textInputAutocapitalization(.never).autocorrectionDisabled()
          .accessibilityIdentifier("archiveSearch")
        if !query.isEmpty {
          Button { query = ""; searching = false } label: {
            Image(systemName: "xmark.circle.fill").foregroundStyle(.secondary)
          }.accessibilityLabel("清除搜尋").accessibilityIdentifier("archiveClear")
        }
      }
      .font(.system(size: 14)).padding(.horizontal, 10)
      .frame(width: compact ? 148 : 200, height: 32)
      .background(.white.opacity(0.08), in: RoundedRectangle(cornerRadius: 10))
      .disabled(listing == nil)
    }.frame(height: 32)
  }

  private var contents: some View {
    ZStack {
      if let listing {
        let members = listing.members(in: folder, matching: query)
        if members.isEmpty {
          Text(query.isEmpty ? "資料夾是空的" : "沒有相符項目").foregroundStyle(.secondary)
        } else {
          ScrollView {
            LazyVStack(spacing: 0) {
              ForEach(members, id: \.path) { member in
                if member.directory {
                  Button {
                    folder = member.path
                    query = ""
                    searching = false
                  } label: { row(member, separator: member.path != members.last?.path) }
                  .accessibilityIdentifier("archiveFolder-" + member.path)
                } else {
                  row(member, separator: member.path != members.last?.path)
                }
              }
            }
          }.id(folder).scrollDismissesKeyboard(.immediately)
        }
      } else if let loadError {
        VStack(spacing: 12) {
          Text(loadError).multilineTextAlignment(.center)
          Button("再試一次") { attempt += 1 }.foregroundStyle(.blue)
        }.padding()
      } else {
        ProgressView("正在載入壓縮檔")
      }
    }
    .frame(maxWidth: .infinity, maxHeight: .infinity)
    .background(.white.opacity(0.055)).clipShape(RoundedRectangle(cornerRadius: 13))
  }

  private func row(_ member: ArchiveListing.Member, separator: Bool) -> some View {
    let entry = Entry(name: member.name, type: member.directory ? "directory" : "file",
                      size: member.size, modified: nil)
    return HStack(spacing: 10) {
      Image("File-" + entry.iconName).resizable().scaledToFit().frame(width: 26, height: 26)
        .accessibilityHidden(true)
      Text(query.isEmpty ? member.name : member.path)
        .font(.system(size: 15)).lineLimit(1).truncationMode(.middle)
      Spacer()
      if member.directory {
        Image(systemName: "chevron.forward").font(.system(size: 13)).foregroundStyle(.secondary)
      } else {
        Text(NativeCopyJob.bytes(member.size)).font(.system(size: 13)).foregroundStyle(.secondary)
      }
    }
    .padding(.horizontal, 14).frame(height: 44).contentShape(Rectangle())
    .overlay(alignment: .bottom) { if separator { Divider().padding(.leading, 50) } }
  }

  private func actions(stacked: Bool, short: Bool) -> some View {
    let layout = stacked ? AnyLayout(VStackLayout(spacing: 8)) : AnyLayout(HStackLayout(spacing: short ? 5 : 10))
    let local = work.rights(file.address.source)?.create == true
    return layout {
      action("解壓縮至目前位置", wide: stacked, short: short) { extract(into: file.address.parent) }.disabled(!local)
      action("解壓縮至「\(stem)」", wide: stacked, short: short, primary: true) { extract(into: nil) }.disabled(!local)
      action("選擇位置…", wide: stacked, short: short) {
        searching = false
        choosing = true
      }.disabled(work.extractionSources.isEmpty)
    }
    .frame(maxWidth: .infinity, alignment: .trailing)
    .disabled(listing == nil || submitting || !work.allows([file], \.download))
  }

  private func action(_ title: String, wide: Bool, short: Bool, primary: Bool = false, perform: @escaping () -> Void)
    -> some View
  {
    Button(action: perform) {
      Text(title).font(.system(size: short ? 12 : 14, weight: primary ? .semibold : .medium))
        .lineLimit(1).truncationMode(.middle)
        .padding(.horizontal, short ? 6 : 14).frame(maxWidth: wide ? .infinity : nil, minHeight: 36)
        .background(primary ? Color(red: 10/255, green: 132/255, blue: 1) : Color.white.opacity(0.09),
                    in: RoundedRectangle(cornerRadius: 10))
    }
  }

  private func extract(into target: FolderAddress?) {
    guard !submitting else { return }
    submitting = true
    Task {
      defer { submitting = false }
      do {
        try await work.extract(file, into: target)
        dismiss()
      } catch {
        if work.isCurrent { issue = error.localizedDescription }
      }
    }
  }

  private func load() async {
    loadError = nil
    do {
      try work.checkSession()
      guard work.allows([file], \.download) else {
        throw ServiceError(status: 403, message: "沒有下載權限，無法預覽壓縮檔。")
      }
      let data = try await work.client.send(
        "finder/archive", query: ["source": file.address.source, "path": file.address.path])
      let value = try await ArchiveListing.decode(data)
      try work.checkSession()
      listing = value
    } catch {
      guard work.isCurrent && !Task.isCancelled else { return }
      switch (error as? ServiceError)?.status {
      case 403: loadError = "你沒有權限預覽此壓縮檔。"
      case 422: loadError = "無法預覽，壓縮檔可能已損壞、已加密或格式不受支援。"
      case 413: loadError = "壓縮檔超出預覽限制。"
      default: loadError = error.localizedDescription
      }
    }
  }
}
