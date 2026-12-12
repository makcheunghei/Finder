import PhotosUI
import SwiftUI

// Delay a file's single tap until the system rules out a double tap. Folders and
// multi-selection keep the standard button gesture and its immediate feedback.
struct FinderFileButton: PrimitiveButtonStyle {
  var doubleTap: (() -> Void)?
  @ViewBuilder func makeBody(configuration: Configuration) -> some View {
    if let doubleTap {
      configuration.label.contentShape(Rectangle())
        .gesture(TapGesture(count: 2).exclusively(before: TapGesture()).onEnded { gesture in
          switch gesture {
          case .first: doubleTap()
          case .second: configuration.trigger()
          }
        })
        .accessibilityAddTraits(.isButton)
        .accessibilityAction { configuration.trigger() }
        .accessibilityAction(named: "打開預覽視窗", doubleTap)
    } else {
      Button(configuration).buttonStyle(.plain)
    }
  }
}

struct FinderBrowser: View {
  let place: NativePlace
  let history: PadHistory?
  let open: (NativePlace) -> Void
  @Environment(FinderWorkspace.self) private var work
  @Environment(\.dynamicTypeSize) private var typeSize
  @Environment(\.verticalSizeClass) private var vertical
  @Environment(FinderDesktopWindow.self) private var window
  @ScaledMetric(relativeTo: .caption2) private var chromeCaptionHeight: CGFloat = 14
  @ScaledMetric(relativeTo: .subheadline) private var iconColumnMinimum: CGFloat = 118
  private var order: FinderOrder {
    get { window.order }
    nonmutating set { window.order = newValue; work.desktop.saveLayout(window) }
  }
  private var reversed: Bool {
    get { window.reversed }
    nonmutating set { window.reversed = newValue; work.desktop.saveLayout(window) }
  }
  @State private var entries: [FinderItem] = []
  @State private var loadedFolder: FolderAddress?
  @State private var requestGeneration = 0
  @State private var moreItem: FinderItem?
  @State private var selection = Set<FolderAddress>()
  @State private var keyboard = PadSelection<FolderAddress>()
  @State private var keyboardReveal: FolderAddress?
  @State private var iconColumns = 1
  @FocusState private var searchFocused: Bool
  @State private var selecting = false
  @State private var loading = false
  @State private var searchVisible = false
  @State private var query = ""
  @State private var error = ""
  @State private var photoInput: PhotosPickerItem?
  @State private var photoTarget: FolderAddress?
  @State private var pickingPhoto = false
  private var pad: Bool { history != nil }
  private var mode: FinderMode { window.mode }
  private var raw: [FinderItem] {
    switch place {
    case .folder(let folder): return folder == loadedFolder ? entries : []
    case .recent:
      return work.marks.filter { ($0.opened ?? 0) > 0 }.sorted {
        ($0.opened ?? 0) > ($1.opened ?? 0)
      }.map(\.item)
    case .tag(let t): return work.marks.filter { ($0.tags ?? []).contains(t) }.map(\.item)
    case .trash: return []
    }
  }
  private struct SearchRequest: Equatable {
    let folder: FolderAddress, term: String, revision: Int
  }
  private var recursiveSearch: SearchRequest? {
    let term = query.trimmingCharacters(in: .whitespacesAndNewlines)
    guard pad, searchVisible, let folder = place.folder, !term.isEmpty else { return nil }
    return SearchRequest(folder: folder, term: term, revision: work.revision)
  }
  @State private var searched: SearchRequest?
  @State private var matches: [FinderItem] = []
  @State private var searchError = ""
  private func search(_ request: SearchRequest?) async {
    guard let request else {
      searched = nil
      matches = []
      searchError = ""
      return
    }
    do {
      try await Task.sleep(for: .milliseconds(220))
      try work.checkSession()
      let results = try await work.client.search(
        request.term, sources: [request.folder.source], in: request.folder)
      try work.checkSession()
      guard recursiveSearch == request else { return }
      matches = results
      searchError = ""
      searched = request
    } catch {
      guard !Task.isCancelled, recursiveSearch == request else { return }
      matches = []
      searchError = error.localizedDescription
      searched = request
    }
  }
  private var files: [FinderItem] {
    if let request = recursiveSearch {
      guard searched == request else { return [] }
      let visible = matches.filter {
        work.hidden || !$0.address.path.split(separator: "/").contains(where: { $0.hasPrefix(".") })
      }
      return order.ordered(visible, reversed: reversed)
    }
    let filtered = raw.filter {
      (work.hidden || !$0.name.hasPrefix("."))
        && (query.isEmpty || $0.name.localizedStandardContains(query))
    }
    return place == .recent ? filtered : order.ordered(filtered, reversed: reversed)
  }
  private var selected: [FinderItem] { files.filter { selection.contains($0.id) } }
  private var effective: FinderItem? {
    let picked = selected
    return picked.first { $0.id == keyboard.cursor } ?? picked.first
      ?? (mode == .gallery ? files.first : nil)
  }
  private var shareItems: [FinderItem] {
    selected.isEmpty ? [effective].compactMap { $0 } : selected
  }
  private var writable: Bool { place.folder.flatMap { work.rights($0.source) }?.create == true }
  private func setMode(_ value: FinderMode) {
    window.mode = value
    work.desktop.saveLayout(window)
  }
  private func activate(_ file: FinderItem) {
    if file.entry.isFolder {
      open(.folder(file.address))
    } else {
      work.openDocument(file, in: files)
    }
  }
  private func tapped(_ file: FinderItem) {
    if pad { searchFocused = false }
    keyboardReveal = nil
    keyboard = PadSelection(cursor: file.id, anchor: file.id)
    if selecting {
      if selection.contains(file.id) {
        selection.remove(file.id)
      } else {
        selection.insert(file.id)
      }
    } else if pad {
      selection = [file.id]
    } else if file.entry.isFolder {
      open(.folder(file.address))
    } else {
      work.inspect(file, in: files)
    }
  }
  private func selectForPointer(_ file: FinderItem) {
    guard !selection.contains(file.id) else { return }
    searchFocused = false
    keyboardReveal = nil
    selection = [file.id]
    keyboard = PadSelection(cursor: file.id, anchor: file.id)
  }
  private func resetSelection() {
    selecting = false
    selection.removeAll()
    keyboard = PadSelection()
    keyboardReveal = nil
  }
  var body: some View {
    ScrollViewReader { proxy in
      browserContent.onChange(of: keyboardReveal) { _, id in
        if pad, mode != .columns, mode != .gallery, let id { proxy.scrollTo(id) }
      }
    }
  }
  private var browserContent: some View {
    VStack(spacing: 0) {
      if let history {
        GeometryReader { g in
          HStack(alignment: .top, spacing: PadChrome.spacing(for: g.size.width)) {
            PadNavigationStrip(title: place.title, history: history, compact: g.size.width < 470)
            if g.size.width >= 720 {
              VStack(spacing: 0) {
                HStack(spacing: 0) {
                  ForEach(FinderMode.allCases) { v in
                    let primary = v == .icons || v == .list
                    Button {
                      setMode(v)
                    } label: {
                      Image(systemName: v.symbol).frame(width: primary ? 40 : 34, height: PadChrome.controlHeight).background(
                        mode == v ? Color.primary.opacity(0.13) : .clear, in: Capsule())
                        .frame(width: primary ? 44 : 34, height: primary ? 44 : PadChrome.controlHeight)
                        .contentShape(Rectangle())
                        .finderPointerHighlight(shape: Capsule(), enabled: mode != v)
                    }.accessibilityLabel(v.title + "檢視").accessibilityIdentifier(
                      "view-" + v.rawValue
                    ).accessibilityAddTraits(mode == v ? .isSelected : [])
                  }
                }
                .padding(.horizontal, 2).frame(height: PadChrome.controlHeight)
                .background(.regularMaterial, in: Capsule())
                PadChrome.caption("顯示方式")
              }
            } else {
              Menu {
                viewOptions
              } label: {
                toolIcon(mode.symbol, "顯示方式")
              }.accessibilityIdentifier("viewMenu")
            }
            if g.size.width >= 580 {
              Menu {
                sortOptions
              } label: {
                toolIcon("line.3.horizontal.decrease", "排序")
              }.accessibilityLabel("排序")
            }
            if g.size.width >= 790 {
              Button {
                work.export(shareItems)
              } label: {
                toolIcon("square.and.arrow.up", "分享")
              }
              .disabled(!work.canExport(shareItems)).accessibilityIdentifier("toolbarShare")
              Menu {
                TagActions(items: shareItems)
              } label: {
                toolIcon("tag", "標籤")
              }
              .disabled(!work.allows(shareItems, \.modify))
            }
            Menu {
              if let item = effective {
                ItemActions(item: item, sequence: files, open: activate, selection: selection,
                  groupActions: true)
                Divider()
              }
              folderMenu
            } label: {
              toolIcon("ellipsis", "動作")
            }.accessibilityLabel("動作").accessibilityIdentifier(
              writable ? "createMenu" : "folderMenu")
            Button {
              searchVisible.toggle()
              if !searchVisible { query = "" }
            } label: {
              toolIcon("magnifyingglass", "搜尋")
            }.accessibilityLabel("搜尋")
            FinderAccountMenu().offset(y: (PadChrome.controlHeight - 44) / 2)
          }.buttonStyle(.plain).padding(.horizontal, PadChrome.inset).padding(.top, PadChrome.topInset)
        }.frame(height: PadChrome.height(for: chromeCaptionHeight))
        Divider()
      }
      if !pad, let folder = place.folder, folder.trail.count >= 3 { pathBar(folder) }
      if searchVisible {
        HStack {
          Image(systemName: "magnifyingglass")
          TextField("搜尋此資料夾", text: $query).textInputAutocapitalization(.never)
            .autocorrectionDisabled()
            .focused($searchFocused).submitLabel(.search)
            .onAppear { if pad { searchFocused = true } }
            .onSubmit { if pad { searchFocused = false } }
            .onKeyPress(.escape) {
              guard pad && searchFocused else { return .ignored }
              closeSearch()
              return .handled
            }
          Button("完成", action: closeSearch)
        }.padding(.horizontal).frame(minHeight: 44)
      }
      filePane.modifier(
        PadMarquee(
          enabled: pad && work.browserKeysAvailable && history?.obscured == false
            && !searchFocused && !pickingPhoto && moreItem == nil,
          selection: $selection, blocked: work.itemDrops.blocksMarquee
        ) { ids in
          let ordered = files.filter { ids.contains($0.id) }
          keyboardReveal = nil
          keyboard = PadSelection(cursor: ordered.last?.id, anchor: ordered.first?.id)
        })
      .finderFolderDrop(mode == .columns ? nil : place.folder, work: work, priority: 10)
      .finderDockPane(verticalScroll: mode != .gallery)
      if pad || place.folder != nil {
        Divider()
        HStack(spacing: 6) {
          if pad, let folder = place.folder { pathBar(folder) }
          Spacer(minLength: 2)
          if let source = place.folder?.source, work.rights(source)?.readOnly == true {
            Text("唯讀").foregroundStyle(.secondary)
          }
          Text(
            selecting || !selected.isEmpty ? "已選取 \(selected.count) 個項目" : "\(files.count) 個項目")
            .fixedSize().layoutPriority(1)
          if let source = place.folder?.source, let free = work.disks[source]?.available {
            Text(" · " + FinderFormat.bytes(free) + " 可用")
          }
          if !pad { Spacer(minLength: 2) }
        }.font(.caption).foregroundStyle(.secondary).lineLimit(1)
          .padding(.horizontal, pad ? PadChrome.inset : 10).frame(minHeight: 28)
          .contentShape(Rectangle())
          .accessibilityElement(children: .contain).accessibilityIdentifier("finderStatusBar")
      }
      if selecting { batchBar }
    }
    .background(pad ? FinderSurface.canvas : Color(uiColor: .systemBackground))
    .modifier(
      PhoneNavigation(
        title: place.title, pad: pad, landscape: vertical == .compact, selecting: selecting,
        writable: writable, allSelected: !files.isEmpty && selected.count == files.count,
        selectAll: { selection = selected.count == files.count ? [] : Set(files.map(\.id)) },
        done: resetSelection, menu: { folderMenu })
    )
    .confirmationDialog(
      moreItem?.name ?? "檔案動作",
      isPresented: Binding(get: { moreItem != nil }, set: { if !$0 { moreItem = nil } }),
      presenting: moreItem
    ) { file in
      ItemActions(item: file, sequence: files, open: activate, selection: selection, groupActions: pad)
    }
    .padKeys(
      active: pad && history?.obscured == false && work.browserKeysAvailable
        && !searchFocused && !pickingPhoto && moreItem == nil
    ) { browserKeys + [work.undoDeletionKey] }
    .onChange(of: place) { _, _ in
      resetSelection()
      searchFocused = false
      searchVisible = false
      query = ""
      error = ""
    }
    .task(id: recursiveSearch) { await search(recursiveSearch) }
    .task(id: LoadID(place: place, revision: work.revision)) { await reload() }
    .photosPicker(
      isPresented: $pickingPhoto, selection: $photoInput, matching: .any(of: [.images, .videos])
    )
    .onChange(of: photoInput) { _, item in
      guard let item, let target = photoTarget else { return }
      photoInput = nil
      work.run {
        guard let copy = try await item.loadTransferable(type: PhotoImport.self) else {
          throw URLError(.cannotDecodeContentData)
        }
        defer { try? FileManager.default.removeItem(at: copy.url.deletingLastPathComponent()) }
        try await work.copies.upload([copy.url], to: target)
        await work.changed()
      }
    }
  }
  private func closeSearch() {
    searchFocused = false
    searchVisible = false
    query = ""
  }

  private var browserKeys: [PadKey] {
    var keys = history?.keys ?? []
    let items = files
    let picked = items.filter { selection.contains($0.id) }
    let layout: FinderMode =
      recursiveSearch != nil || (mode == .columns && place.folder == nil) ? .list : mode
    for (key, view) in zip(["1", "2", "3", "4"], FinderMode.allCases) {
      keys.append(PadKey(view.title + "檢視", key, .command) { setMode(view) })
    }
    keys.append(
      PadKey("搜尋", "f", .command) {
        searchVisible = true
        searchFocused = true
      })
    keys.append(PadKey("顯示或隱藏隱藏檔案", ".", [.command, .shift]) { work.toggleHidden() })
    if let closePanel = work.transferPanelCloseKey {
      keys.append(closePanel)
    } else if searchVisible || !picked.isEmpty || selecting {
      keys.append(
        PadKey("結束搜尋或取消選取", UIKeyCommand.inputEscape) {
          if searchVisible { closeSearch() } else { resetSelection() }
        })
    }
    if !items.isEmpty {
      keys.append(
        PadKey("全選", "a", .command) {
          selection = Set(items.map(\.id))
          keyboard = PadSelection(cursor: items.last?.id, anchor: items.first?.id)
        })
      let step = layout == .icons ? iconColumns : 1
      var directions = [
        (UIKeyCommand.inputUpArrow, -step, "上"), (UIKeyCommand.inputDownArrow, step, "下"),
      ]
      if layout == .icons || layout == .gallery {
        directions += [
          (UIKeyCommand.inputLeftArrow, -1, "左"), (UIKeyCommand.inputRightArrow, 1, "右"),
        ]
      }
      for (input, offset, label) in directions {
        keys.append(
          PadKey("向" + label + "選取", input) {
            selection = keyboard.move(
              by: offset, extending: false, through: items, selected: selection)
            keyboardReveal = keyboard.cursor
          })
        keys.append(
          PadKey("向" + label + "延伸選取", input, .shift) {
            selection = keyboard.move(
              by: offset, extending: true, through: items, selected: selection)
            keyboardReveal = keyboard.cursor
          })
      }
    }
    if let folder = place.folder {
      if folder.path != "/" {
        let up = { open(.folder(folder.parent)) }
        keys.append(PadKey("上層資料夾", UIKeyCommand.inputUpArrow, .command, up))
        if layout == .columns { keys.append(PadKey("上一欄", UIKeyCommand.inputLeftArrow, [], up)) }
      }
      if writable {
        keys.append(
          PadKey("新增資料夾", "n", [.command, .shift]) { work.create(folder, directory: true) })
      }
      if work.canPaste(into: folder, copy: true) {
        keys.append(PadKey("貼上項目", "v", .command) { work.paste(into: folder, copy: true) })
      }
      if work.canPaste(into: folder, copy: false) {
        keys.append(
          PadKey("搬移項目至此", "v", [.command, .alternate]) { work.paste(into: folder, copy: false) })
      }
    }
    if picked.count == 1, let file = picked.first {
      let openFile = { activate(file) }
      keys.append(PadKey("開啟所選項目", "o", .command, openFile))
      keys.append(PadKey("開啟所選項目", UIKeyCommand.inputDownArrow, .command, openFile))
      keys.append(PadKey("取得資料", "i", .command) { work.sheet = .info(file) })
      keys.append(PadKey("顯示項目資料", "i", [.command, .alternate]) { work.sheet = .info(file) })
      if file.entry.isFolder && layout == .columns {
        keys.append(PadKey("下一欄", UIKeyCommand.inputRightArrow, [], openFile))
      }
      if work.rights(file.address.source)?.modify == true {
        keys.append(PadKey("重新命名", "\r") { work.rename(file) })
      }
    }
    let current =
      picked.first { $0.id == keyboard.cursor } ?? picked.first
      ?? (mode == .gallery ? items.first : nil)
    if let item = current.flatMap({ $0.entry.isFolder ? picked.first { !$0.entry.isFolder } : $0 }) {
      let preview = { work.inspect(item, in: picked.count > 1 ? picked : items) }
      keys.append(PadKey("快速查看", " ", [], preview))
      keys.append(PadKey("快速查看", "y", .command, preview))
    }
    if !picked.isEmpty {
      let canCopy = work.allows(picked, \.download)
      if canCopy || work.allows(picked, \.modify) {
        keys.append(PadKey("複製項目", "c", .command) { work.clipboard = picked })
      }
      if canCopy && work.allows(picked, \.create) {
        keys.append(PadKey("製作副本", "d", .command) { work.duplicate(picked) })
      }
      if work.allows(picked, \.delete) {
        keys.append(
          PadKey("移到回收筒", "\u{8}", .command) {
            work.remove(picked)
            resetSelection()
          })
      }
    }
    return keys
  }
  private struct LoadID: Hashable {
    let place: NativePlace
    let revision: Int
  }
  private func reload() async {
    requestGeneration += 1
    let generation = requestGeneration
    let current = place
    guard let folder = current.folder else {
      entries = []
      loading = false
      error = ""
      return
    }
    loading = true
    error = ""
    do {
      try work.checkSession()
      let items = try await work.client.contents(folder)
      try work.checkSession()
      guard generation == requestGeneration else { return }
      loadedFolder = folder
      entries = items
      if recursiveSearch == nil { selection.formIntersection(Set(items.map(\.id))) }
      loading = false
    } catch {
      if !Task.isCancelled && generation == requestGeneration {
        self.error = error.localizedDescription
        loading = false
      }
    }
  }
  private func pathBar(_ folder: FolderAddress) -> some View {
    ScrollView(.horizontal) {
      HStack(spacing: 5) {
        ForEach(folder.trail) { part in
          if part.path != "/" { Image(systemName: "chevron.forward").font(.caption2) }
          Button {
            open(.folder(part))
          } label: {
            Label(part.name, systemImage: part.path == "/" ? "externaldrive" : "folder").lineLimit(
              1)
          }
          .accessibilityIdentifier("crumb-" + part.name)
          .finderFolderDrop(part, work: work, enter: { open(.folder(part)) })
        }
      }
    }.scrollIndicators(.hidden).font(.caption).buttonStyle(.plain).padding(
      .horizontal, pad ? 0 : 12)
  }
  private func toolIcon(_ icon: String, _ title: String) -> some View {
    VStack(spacing: 2) {
      Image(systemName: icon).frame(width: 38, height: PadChrome.controlHeight).background(
        .regularMaterial, in: Capsule())
        .finderPointerHighlight(shape: Capsule())
      PadChrome.caption(title)
    }.frame(minWidth: 44).contentShape(Rectangle())
  }
  @ViewBuilder private var viewOptions: some View {
    ForEach(pad ? FinderMode.allCases : [.list, .icons]) { v in
      Button {
        setMode(v)
      } label: {
        Label(v.title + "檢視", systemImage: v == mode ? "checkmark" : v.symbol)
      }.accessibilityIdentifier("view-" + v.rawValue)
    }
  }
  @ViewBuilder private var sortOptions: some View {
    Picker("排序", selection: Binding(get: { order }, set: { order = $0 })) { ForEach(FinderOrder.allCases) { Text($0.rawValue).tag($0) } }
    Toggle("遞減", isOn: Binding(get: { reversed }, set: { reversed = $0 }))
  }
  @ViewBuilder private var folderMenu: some View {
    Button(selecting ? "完成選取" : "選取") {
      if selecting {
        resetSelection()
      } else {
        selecting = true
        selection = []
      }
    }
    if let folder = place.folder, writable {
      Button {
        work.create(folder, directory: true)
      } label: {
        Label("新增資料夾", systemImage: "folder.badge.plus")
      }
      Button("新增空白檔案") { work.create(folder, directory: false) }
      Button("從檔案上傳") { work.pickFiles(folder) }
      Button("從相片上傳") {
        photoTarget = folder
        pickingPhoto = true
      }
    }
    if let folder = place.folder {
      if work.canPaste(into: folder, copy: true) {
        Button("貼上項目") { work.paste(into: folder, copy: true) }
      }
      if work.canPaste(into: folder, copy: false) {
        Button("搬移項目至此") { work.paste(into: folder, copy: false) }
      }
    }
    Divider()
    viewOptions
    Menu("排序") { sortOptions }
    Button("搜尋此資料夾") { searchVisible = true }
    Button(work.hidden ? "隱藏隱藏檔案" : "顯示隱藏檔案") { work.toggleHidden() }
    Button("重新整理") {
      Task {
        await reload()
        await work.loadMarks()
      }
    }
  }
  @ViewBuilder private var filePane: some View {
    // Keep the empty destination on the Finder keyboard responder, so it can receive Command-V.
    if pad && (work.copies.expanded || !files.isEmpty)
      && (recursiveSearch != nil || mode == .icons || mode == .list
        || (mode == .columns && place.folder == nil))
    {
      padFileScroll
    } else if pad && work.copies.expanded {
      fileContent().modifier(FixedCopyProgressInset())
    } else {
      fileContent()
    }
  }

  private enum PadScrollAnchor { case start }

  private var padFileScroll: some View {
    GeometryReader { geometry in
      let width = max(0, geometry.size.width - 2 * PadChrome.paneInset)
      let columns = max(1, min(8, Int((width + 12) / (iconColumnMinimum + 12))))
      ScrollViewReader { scroll in
        ScrollView {
          VStack(spacing: PadChrome.paneSpacing) {
            if work.copies.expanded {
              CopyProgressPanel().finderMarqueeExclusion().frame(maxWidth: .infinity)
            }
            VStack(spacing: 0) {
              fileContent(width: width, iconColumnCount: columns)
              blankSpace
            }
          }
          .padding(PadChrome.paneInset)
          .frame(minHeight: geometry.size.height, alignment: .top)
          .id(PadScrollAnchor.start)
        }
        .finderMarqueeArea()
        .refreshable { await reload() }
        .onChange(of: work.copies.expanded) { _, open in
          if open { scroll.scrollTo(PadScrollAnchor.start, anchor: .top) }
        }
        .onChange(of: mode) { _, _ in scroll.scrollTo(PadScrollAnchor.start, anchor: .top) }
      }
      .onChange(of: columns, initial: true) { _, count in iconColumns = count }
    }
  }

  @ViewBuilder private func fileContent(width: CGFloat = 0, iconColumnCount: Int = 1) -> some View {
    if let request = recursiveSearch, searched != request {
      ProgressView("正在搜尋子資料夾").frame(maxWidth: .infinity, maxHeight: .infinity)
    } else if recursiveSearch != nil && !searchError.isEmpty {
      ContentUnavailableView(
        "搜尋失敗", systemImage: "magnifyingglass", description: Text(searchError))
    } else if recursiveSearch != nil && !files.isEmpty {
      padList(width: width)
    } else if (loading || loadedFolder != place.folder) && raw.isEmpty && place.folder != nil
      && error.isEmpty
    {
      ProgressView().frame(maxWidth: .infinity, maxHeight: .infinity)
    } else if !error.isEmpty {
      ContentUnavailableView {
        Label("無法讀取資料夾", systemImage: "exclamationmark.circle")
      } description: {
        Text(error)
      } actions: {
        Button("再試一次") { Task { await reload() } }
      }
    } else if pad && recursiveSearch == nil && mode == .columns, let folder = place.folder {
      FinderColumns(
        folder: folder, current: files, selected: effective, selection: selection, order: order,
        reversed: reversed, selecting: selecting,
        open: open, select: tapped, present: activate, selectForPointer: selectForPointer,
        keyboardReveal: keyboardReveal)
    } else if files.isEmpty {
      VStack(spacing: 8) {
        if !pad || !query.isEmpty {
          ContentUnavailableView(
            query.isEmpty ? (place.folder == nil ? "沒有項目" : "資料夾沒有項目") : "沒有相符項目",
            systemImage: query.isEmpty ? "folder" : "magnifyingglass")
        }
      }
      .frame(maxWidth: .infinity, maxHeight: .infinity).contentShape(Rectangle()).contextMenu {
        folderMenu
      }
    } else if pad && mode == .gallery {
      FinderGallery(
        items: files, selected: effective, selection: selection, select: tapped, open: activate,
        selecting: selecting, selectForPointer: selectForPointer, keyboardReveal: keyboardReveal)
      .padding(.bottom, 66)
    } else if mode == .icons {
      if pad {
        let columns = Array(
          repeating: GridItem(.flexible(minimum: 0), spacing: 12, alignment: .top),
          count: iconColumnCount)
        iconGrid(columns, spacing: 12)
      } else {
        phoneIcons
      }
    } else if pad {
      padList(width: width)
    } else {
      phoneList
    }
  }
  private var batchBar: some View {
    HStack {
      Button {
        work.export(selected)
      } label: {
        Label("分享", systemImage: "square.and.arrow.up")
      }.disabled(!work.canExport(selected))
      Spacer()
      Button {
        work.sheet = .destination(selected, false)
      } label: {
        Label("搬移", systemImage: "folder")
      }.disabled(
        !work.allows(selected, \.modify)
          || !work.sources.contains { $0.permissions.create == true })
      Spacer()
      Button {
        work.sheet = .destination(selected, true)
      } label: {
        Label("複製", systemImage: "doc.on.doc")
      }.disabled(
        !work.allows(selected, \.download)
          || !work.sources.contains { $0.permissions.create == true })
      Spacer()
      Button(role: .destructive) {
        work.remove(selected)
        resetSelection()
      } label: {
        Label("移到回收筒", systemImage: "trash")
      }.disabled(!work.allows(selected, \.delete))
      if pad {
        Spacer()
        Button("完成", action: resetSelection)
      }
    }.labelStyle(.iconOnly).padding(.horizontal, 24).frame(minHeight: 46)
  }
  @ViewBuilder private func cell<V: View>(_ item: FinderItem, @ViewBuilder content: () -> V)
    -> some View
  {
    let selected = selection.contains(item.id)
    Button {
      tapped(item)
    } label: {
      content().contentShape(Rectangle())
    }
    .buttonStyle(FinderFileButton(doubleTap: !pad && !selecting && !item.entry.isFolder ? { activate(item) } : nil))
    .accessibilityLabel(item.name).accessibilityIdentifier("entry-" + item.name)
    .accessibilityAddTraits(selected ? .isSelected : [])
    .id(item.id).finderCellBounds(item.id)
    .simultaneousGesture(TapGesture(count: 2).onEnded { if pad && !selecting { activate(item) } })
    .finderItemDrag(item, selected: selection, sequence: files, work: work,
      pointerHighlight: !selected, selectForPointer: { selectForPointer(item) }) {
      open(.folder(item.address))
    }
    .contextMenu {
      ItemActions(item: item, sequence: files, open: activate, selection: selection, groupActions: pad)
    }
  }
  private var phoneIcons: some View {
    GeometryReader { geometry in
      let phoneCount =
        typeSize.isAccessibilitySize || geometry.size.width < 375
        ? 2 : (vertical == .compact ? min(6, max(3, Int(geometry.size.width / 112))) : 3)
      let columns = Array(
        repeating: GridItem(.flexible(), spacing: 6, alignment: .top), count: phoneCount)
      ScrollView {
        VStack(alignment: .leading, spacing: 0) {
          iconGrid(columns, spacing: 16).padding(.horizontal, 16).padding(.top, 18)
          blankSpace
        }.frame(minHeight: geometry.size.height, alignment: .top)
      }.refreshable { await reload() }
    }
  }

  private func iconGrid(_ columns: [GridItem], spacing: CGFloat) -> some View {
    LazyVGrid(columns: columns, alignment: .leading, spacing: spacing) {
      ForEach(files) { file in
        cell(file) {
          VStack(spacing: 5) {
            ZStack(alignment: .bottomTrailing) {
              NativeFileIcon(item: file, size: 64)
              if selecting { check(file) }
            }
            Text(file.name).font(.subheadline).multilineTextAlignment(.center)
              .lineLimit(2, reservesSpace: pad).truncationMode(.middle)
              .padding(.horizontal, 4)
              .background(selection.contains(file.id) ? Color.accentColor : .clear, in: RoundedRectangle(cornerRadius: 4))
              .foregroundStyle(selection.contains(file.id) ? Color.white : .primary)
            if !pad && !file.entry.isFolder {
              Text(FinderFormat.bytes(file.entry.size)).font(.caption2).foregroundStyle(.secondary)
            }
          }.frame(maxWidth: .infinity, minHeight: pad ? nil : 90, alignment: .top)
        }
      }
    }
  }
  private func check(_ f: FinderItem) -> some View {
    Image(systemName: selection.contains(f.id) ? "checkmark.circle.fill" : "circle")
      .foregroundStyle(selection.contains(f.id) ? Color.accentColor : .secondary)
  }
  private var blankSpace: some View {
    Color.clear.frame(maxWidth: .infinity, minHeight: 72, maxHeight: .infinity).contentShape(
      Rectangle()
    ).onTapGesture {
      if !selecting { resetSelection() }
    }.contextMenu { folderMenu }.accessibilityHidden(true)
  }
  private var phoneList: some View {
    GeometryReader { geo in
      ScrollViewReader { proxy in
        List {
          ForEach(files) { f in
            cell(f) {
              HStack(spacing: 12) {
                if selecting { check(f) }
                NativeFileIcon(item: f, size: 36)
                VStack(alignment: .leading, spacing: 3) {
                  Text(f.name).lineLimit(2).truncationMode(.middle)
                  Text(
                    FinderFormat.date(f.entry.modified)
                      + (f.entry.isFolder ? "" : " · " + FinderFormat.bytes(f.entry.size))
                  ).font(.caption).foregroundStyle(.secondary)
                }
                Spacer()
                if f.entry.isFolder && !selecting {
                  Image(systemName: "chevron.forward").font(.caption).foregroundStyle(.tertiary)
                }
              }.frame(minHeight: 52)
            }.swipeActions(edge: .trailing, allowsFullSwipe: false) {
              if work.rights(f.address.source)?.delete == true {
                Button("移到回收筒", role: .destructive) { work.remove([f]) }
              }
              Button("更多") { moreItem = f }
            }.swipeActions(edge: .leading, allowsFullSwipe: false) {
              Button("取得資料") { work.sheet = .info(f) }.tint(.blue)
            }
          }
          blankSpace.frame(minHeight: max(72, geo.size.height - CGFloat(files.count) * 52 - 16))
            .listRowSeparator(.hidden)
        }.listStyle(.plain).refreshable { await reload() }
          .onChange(of: entries) { _, current in
            if let target = work.reveal, target.parent == place.folder,
              current.contains(where: { $0.id == target })
            {
              proxy.scrollTo(target, anchor: .center)
              work.reveal = nil
            }
          }
      }
    }
  }
  private func padList(width: CGFloat) -> some View {
    let layout = PadListLayout(width: width)
    return VStack(spacing: 0) {
      layout.line {
        listHeading("名稱", .name, id: "name").padding(.leading, PadListLayout.iconLead)
      } date: {
        listHeading("修改日期", .date, id: "date")
      } size: {
        listHeading("大小", .size, id: "size")
      } kind: {
        listHeading("種類", .kind, id: "kind")
      }
      .padding(.horizontal, PadListLayout.rowInset).padding(.vertical, PadListLayout.blockInset)
      Divider()
      LazyVStack(spacing: 0) {
        ForEach(Array(files.enumerated()), id: \.element.id) { index, file in
          cell(file) {
            layout.line {
              HStack(spacing: PadListLayout.gutter) {
                NativeFileIcon(item: file, size: PadListLayout.iconSize)
                VStack(alignment: .leading, spacing: 1) {
                  Text(file.name).lineLimit(1).truncationMode(.middle)
                  if recursiveSearch != nil {
                    Text(file.address.source + file.address.parent.path).font(.caption).lineLimit(1)
                      .truncationMode(.middle)
                  }
                }
              }
            } date: {
              Text(FinderFormat.date(file.entry.modified))
            } size: {
              Text(file.entry.isFolder ? "—" : FinderFormat.bytes(file.entry.size))
            } kind: {
              Text(file.kind)
            }.font(.subheadline)
              .padding(.horizontal, PadListLayout.rowInset).padding(.vertical, PadListLayout.blockInset)
              .foregroundStyle(selection.contains(file.id) ? Color.white : .primary)
              .background(
                selection.contains(file.id)
                  ? Color.accentColor
                  : (index.isMultiple(of: 2) ? .clear : Color.primary.opacity(0.045)),
                in: RoundedRectangle(cornerRadius: 5))
          }
        }
      }
    }
  }
  private func listHeading(_ title: String, _ by: FinderOrder, id: String) -> some View {
    Button {
      if order == by {
        reversed.toggle()
      } else {
        order = by
        reversed = false
      }
    } label: {
      HStack(spacing: 3) {
        Text(title)
        if order == by {
          Image(systemName: reversed ? "chevron.down" : "chevron.up").font(.system(size: 8))
        }
      }
    }.font(.caption.weight(.semibold)).foregroundStyle(.secondary).buttonStyle(.plain)
      .accessibilityLabel(title).accessibilityIdentifier("list-header-" + id)
  }
}
private struct PadListLayout {
  static let gutter: CGFloat = 10
  static let iconSize: CGFloat = 26
  static let iconLead = iconSize + gutter
  static let rowInset: CGFloat = 8
  static let blockInset: CGFloat = 7
  let width: CGFloat

  func line<Name: View, Date: View, Size: View, Kind: View>(
    @ViewBuilder name: () -> Name, @ViewBuilder date: () -> Date,
    @ViewBuilder size: () -> Size, @ViewBuilder kind: () -> Kind
  ) -> some View {
    HStack(spacing: Self.gutter) {
      name().frame(maxWidth: .infinity, alignment: .leading)
      let paneWidth = width + 2 * PadChrome.paneInset
      if paneWidth >= 560 { date().lineLimit(1).frame(width: 150, alignment: .leading) }
      if paneWidth >= 300 { size().lineLimit(1).frame(width: 82, alignment: .trailing) }
      if paneWidth >= 630 {
        kind().lineLimit(1).frame(width: max(90, min(200, width * 0.23)), alignment: .leading)
      }
    }
  }
}
private struct PhoneNavigation<MenuContent: View>: ViewModifier {
  let title: String, pad: Bool, landscape: Bool, selecting: Bool, writable: Bool, allSelected: Bool
  let selectAll: () -> Void, done: () -> Void
  @ViewBuilder let menu: () -> MenuContent
  func body(content: Content) -> some View {
    if pad {
      content
    } else {
      content.navigationTitle(title).navigationBarTitleDisplayMode(landscape ? .inline : .large)
        .toolbar {
          if !selecting {
            ToolbarItemGroup(placement: .topBarTrailing) { NativeCopyButton(); PhoneSearchAndAccount() }
          }
          if selecting {
            ToolbarItem(placement: .topBarLeading) {
              Button(allSelected ? "取消全選" : "全選", action: selectAll)
            }
          }
          ToolbarItem(placement: .topBarTrailing) {
            if selecting {
              Button("完成", action: done)
            } else {
              Menu(content: menu, label: { Image(systemName: "ellipsis.circle") })
                .accessibilityLabel("更多").accessibilityIdentifier(
                  writable ? "createMenu" : "folderMenu")
            }
          }
        }
    }
  }
}
struct PhotoImport: Transferable {
  let url: URL
  static var transferRepresentation: some TransferRepresentation {
    FileRepresentation(importedContentType: .data) { file in
      let dir = FileManager.default.temporaryDirectory.appending(
        path: "Finder-Photo-" + UUID().uuidString, directoryHint: .isDirectory)
      try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
      let target = dir.appendingPathComponent(file.file.lastPathComponent)
      do { try FileManager.default.copyItem(at: file.file, to: target) } catch {
        try? FileManager.default.removeItem(at: dir)
        throw error
      }
      return Self(url: target)
    }
  }
}
