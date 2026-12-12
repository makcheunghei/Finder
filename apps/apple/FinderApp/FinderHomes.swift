import SwiftUI

struct PadHistory {
  var sidebar: () -> Void
  var back: (() -> Void)?
  var forward: (() -> Void)?
  var newTab: () -> Void
  var obscured = false
  var keys: [PadKey] {
    var keys = [PadKey("顯示或隱藏側邊欄", "s", [.command, .alternate], sidebar),
                PadKey("新增分頁", "t", .command, newTab)]
    if let back { keys.append(PadKey("返回", "[", .command, back)) }
    if let forward { keys.append(PadKey("前進", "]", .command, forward)) }
    return keys
  }
}
enum FinderSurface {
  static let canvas = Color(
    uiColor: UIColor { $0.userInterfaceStyle == .dark ? UIColor(white: 0.14, alpha: 1) : .white })
  static let sidebar = Color(
    uiColor: UIColor {
      $0.userInterfaceStyle == .dark
        ? UIColor(white: 0.165, alpha: 1) : UIColor(white: 0.953, alpha: 1)
    })
}
enum PadChrome {
  static let inset: CGFloat = 14
  static let height: CGFloat = 66
  static let paneInset: CGFloat = 20
  static let paneSpacing: CGFloat = 22
  static let controlHeight: CGFloat = 34
  static let topInset: CGFloat = 8

  static func spacing(for width: CGFloat) -> CGFloat { width < 470 ? 4 : 8 }
  static func height(for caption: CGFloat) -> CGFloat {
    max(height, topInset + controlHeight + caption + 4)
  }

  static func caption(_ title: String) -> some View {
    Text(title).font(.caption2).foregroundStyle(.secondary).lineLimit(1)
  }
}
struct PadFinder: View {
  let window: FinderDesktopWindow
  @Environment(FinderWorkspace.self) private var work
  @State private var history: [NativePlace] = []
  @State private var index = 0
  @State private var sidebar = true
  @State private var narrowSidebar = false
  @Environment(\.accessibilityReduceMotion) private var reduceMotion
  @ScaledMetric(relativeTo: .caption2) private var chromeCaptionHeight: CGFloat = 14
  private var place: NativePlace { history.indices.contains(index) ? history[index] : .recent }
  private func navigate(_ next: NativePlace) {
    narrowSidebar = false
    if !history.isEmpty && next == place { return }
    history = Array(history.prefix(index + 1)) + [next]
    index = history.count - 1
  }
  var body: some View {
    GeometryReader { g in
      let wide = g.size.width >= 720
      let buttons = PadHistory(
        sidebar: {
          if wide { withAnimation(reduceMotion ? nil : .easeInOut(duration: 0.2)) { sidebar.toggle() } }
          else { narrowSidebar.toggle() }
        },
        back: index > 0 ? { index -= 1 } : nil,
        forward: index + 1 < history.count ? { index += 1 } : nil, newTab: work.desktop.newTab, obscured: narrowSidebar || work.desktop.activeID != window.id)
      HStack(spacing: 0) {
        if wide && sidebar {
          sidebarView.frame(width: g.size.width < 960 ? 176 : 204)
          Divider()
        }
        Group {
          if place == .trash {
            VStack(spacing: 0) {
              HStack(alignment: .top) {
                PadNavigationStrip(title: place.title, history: buttons, compact: g.size.width < 470)
                FinderAccountMenu().offset(y: (PadChrome.controlHeight - 44) / 2)
              }.padding(.horizontal, PadChrome.inset).padding(.top, PadChrome.topInset)
                .frame(height: PadChrome.height(for: chromeCaptionHeight), alignment: .top)
              Divider()
              NavigationStack {
                TrashScreen(history: buttons).toolbar(.hidden, for: .navigationBar)
              }.modifier(FixedCopyProgressInset())
            }
          } else {
            FinderBrowser(place: place, history: buttons, open: navigate)
          }
        }.frame(maxWidth: .infinity, maxHeight: .infinity)
      }
      .background(FinderSurface.canvas.ignoresSafeArea())
      .sheet(isPresented: $narrowSidebar) {
        sidebarView.padKeys(active: work.sheet == nil) {
          [
            PadKey("關閉側邊欄", UIKeyCommand.inputEscape) { narrowSidebar = false },
            PadKey("關閉側邊欄", "s", [.command, .alternate]) { narrowSidebar = false },
          ]
        }.presentationDetents([.medium, .large])
      }
    }.onAppear {
      guard history.isEmpty else { return }
      navigate(window.initialPlace ?? work.sources.first.map { .folder(.init(source: $0.name, path: "/")) } ?? .recent)
    }.onChange(of: place, initial: true) { _, next in
      window.place = next
      window.title = next.title
    }
  }
  private var sidebarView: some View {
    VStack(alignment: .leading, spacing: 0) {
      HStack {
        Image("File-finder").resizable().frame(width: 30, height: 30)
        Text("Finder").font(.headline)
        Spacer()
      }.padding(.horizontal, 16).frame(height: PadChrome.height(for: chromeCaptionHeight))
      ScrollView {
        VStack(alignment: .leading, spacing: 2) {
          row("最近項目", "clock", .recent)
          if !work.favorites.isEmpty {
            heading("喜好項目")
            ForEach(work.favorites) { f in row(f.name, "folder", .folder(f.address)) }
          }
          heading("位置")
          ForEach(work.sources) { scope in
            row(scope.name, "externaldrive", .folder(.init(source: scope.name, path: "/")))
              .accessibilityIdentifier("source-" + scope.name)
          }
          row("回收筒", "trash", .trash).accessibilityIdentifier("trashSidebar")
          heading("標籤")
          ForEach(FinderFormat.colors, id: \.0) { name, color in
            row(name, "circle.fill", .tag(name), color: color)
          }
          ForEach(
            work.usedTags.filter { tag in !FinderFormat.colors.contains { $0.0 == tag } },
            id: \.self
          ) { tag in row(tag, "tag", .tag(tag)) }
        }.padding(.horizontal, 8).padding(.bottom, 16)
      }
    }.frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
      .background(FinderSurface.sidebar.ignoresSafeArea())
  }
  private func heading(_ text: String) -> some View {
    Text(text).font(.caption.weight(.semibold)).foregroundStyle(.secondary).padding(.leading, 9)
      .padding(.top, 17).padding(.bottom, 4)
  }
  private func row(
    _ title: String, _ icon: String, _ next: NativePlace, color: Color = .accentColor
  ) -> some View {
    let active =
      next == place || (next.folder?.path == "/" && next.folder?.source == place.folder?.source)
    return Button {
      navigate(next)
    } label: {
      HStack(spacing: 9) {
        Image(systemName: icon).foregroundStyle(color).font(.system(size: 15)).frame(width: 20)
        Text(title).font(.subheadline).lineLimit(1)
        Spacer()
      }
      .padding(.horizontal, 8).frame(minHeight: 35).contentShape(Rectangle())
      .background(
        active ? Color.primary.opacity(0.09) : .clear, in: RoundedRectangle(cornerRadius: 8))
    }.buttonStyle(.plain).accessibilityAddTraits(active ? .isSelected : [])
      .finderPointerHighlight(enabled: !active)
      .finderFolderDrop(next.folder, work: work, enter: { navigate(next) })
  }
}
struct PadNavigationStrip: View {
  let title: String, history: PadHistory
  var compact = false
  var body: some View {
    HStack(spacing: compact ? 4 : 8) {
      Button(action: history.sidebar) {
        Image(systemName: "sidebar.left").frame(width: 44, height: 44).contentShape(Rectangle())
          .finderPointerHighlight(shape: Capsule())
      }.accessibilityLabel("側邊欄").frame(height: PadChrome.controlHeight)
      if compact {
        Menu {
          Button("返回", systemImage: "chevron.backward") { history.back?() }.disabled(history.back == nil)
          Button("前進", systemImage: "chevron.forward") { history.forward?() }.disabled(history.forward == nil)
        } label: {
          Image(systemName: "chevron.backward").frame(width: 34, height: PadChrome.controlHeight)
            .background(.regularMaterial, in: Capsule()).finderPointerHighlight(shape: Capsule())
        }.accessibilityLabel("導覽")
      } else {
        HStack(spacing: 0) {
          Button {
            history.back?()
          } label: {
            Image(systemName: "chevron.backward").frame(width: 31, height: PadChrome.controlHeight)
              .finderPointerHighlight(shape: Capsule())
          }.disabled(history.back == nil).accessibilityLabel("返回")
          Divider().frame(height: 16)
          Button {
            history.forward?()
          } label: {
            Image(systemName: "chevron.forward").frame(width: 31, height: PadChrome.controlHeight)
              .finderPointerHighlight(shape: Capsule())
          }.disabled(history.forward == nil).accessibilityLabel("前進")
        }.background(.regularMaterial, in: Capsule())
      }
      Text(title).font(.headline).lineLimit(1).truncationMode(.middle).accessibilityAddTraits(
        .isHeader)
      Spacer(minLength: 0)
      NativeCopyButton(pad: true).frame(height: PadChrome.controlHeight)
    }.buttonStyle(.plain).frame(height: PadChrome.controlHeight)
  }
}
enum PhoneTab: Hashable { case browse, recent, search }
struct PhoneFinder: View {
  @Bindable var window: FinderDesktopWindow
  @Environment(FinderWorkspace.self) private var work
  @Environment(\.verticalSizeClass) private var vertical
  @State private var openedInitialLocation = false
  @State private var path: [NativePlace] = []
  @State private var shortcutToRename: FinderItem?
  @State private var alias = ""
  @State private var positionsOpen = true
  @State private var favoritesOpen = true
  @State private var trashOpen = true
  @State private var tagsOpen = true
  private func open(_ place: NativePlace) {
    window.phoneSection = .browse
    if let folder = place.folder {
      path = folder.trail.map(NativePlace.folder)
    } else {
      path = [place]
    }
  }
  var body: some View {
    TabView(selection: $window.phoneSection) {
      NavigationStack(path: $path) {
        List {
          Section(isExpanded: $positionsOpen) {
            ForEach(work.sources) { s in
              NavigationLink(value: NativePlace.folder(.init(source: s.name, path: "/"))) {
                HStack {
                  Label(s.name, systemImage: "externaldrive")
                  Spacer()
                  if let free = work.disks[s.name]?.available {
                    Text(FinderFormat.bytes(free) + " 可用").font(.caption).foregroundStyle(
                      .secondary)
                  }
                  if s.permissions.readOnly {
                    Text("唯讀").font(.caption).foregroundStyle(.secondary)
                  }
                }
              }.accessibilityIdentifier("source-" + s.name)
            }
          } header: {
            Text("位置")
          }
          Section(isExpanded: $favoritesOpen) {
            if work.favorites.isEmpty { Text("未有喜好項目").foregroundStyle(.secondary) }
            ForEach(work.favorites) { f in
              NavigationLink(value: NativePlace.folder(f.address)) {
                Label(f.name, systemImage: "folder")
              }
              .contextMenu {
                Button("更改捷徑名稱") {
                  alias = f.name
                  shortcutToRename = f
                }
                Button("從喜好項目移除") { work.setFavorite(f, enabled: false) }
              }
            }
          } header: {
            Text("喜好項目")
          }
          Section(isExpanded: $trashOpen) {
            NavigationLink(value: NativePlace.trash) {
              HStack {
                Label("回收筒", systemImage: "trash")
                Spacer()
                Text(
                  "\(work.removed.count) 個 · "
                    + FinderFormat.bytes(work.removed.reduce(0) { $0 + $1.size })
                ).font(.caption).foregroundStyle(.secondary)
              }
            }.accessibilityIdentifier("trashSidebar")
          } header: {
            Text("回收筒")
          }
          if !work.usedTags.isEmpty {
            Section(isExpanded: $tagsOpen) {
              ForEach(work.usedTags, id: \.self) { t in
                NavigationLink(value: NativePlace.tag(t)) { Label(t, systemImage: "tag") }
              }
            } header: {
              Text("標籤")
            }
          }
        }.listStyle(.insetGrouped).finderDockPane().navigationTitle("瀏覽").navigationBarTitleDisplayMode(
          vertical == .compact ? .inline : .large
        )
        .toolbar {
          NativeCopyButton()
          PhoneSearchAndAccount()
        }
        .alert(
          "更改捷徑名稱",
          isPresented: Binding(
            get: { shortcutToRename != nil }, set: { if !$0 { shortcutToRename = nil } }),
          presenting: shortcutToRename
        ) { item in
          TextField("捷徑名稱", text: $alias)
          Button("取消", role: .cancel) {}
          Button("完成") { work.renameShortcut(item, to: alias) }.disabled(
            alias.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty)
        }
        .navigationDestination(for: NativePlace.self) { place in
          if place == .trash {
            TrashScreen()
          } else {
            FinderBrowser(place: place, history: nil, open: open)
          }
        }
      }.tabItem { Label("瀏覽", systemImage: "folder") }.tag(PhoneTab.browse)
      NavigationStack { FinderBrowser(place: .recent, history: nil, open: open) }
        .tabItem { Label("最近項目", systemImage: "clock") }.tag(PhoneTab.recent)
      NavigationStack { NativeSearch(open: open) }.tabItem {
        Label("搜尋", systemImage: "magnifyingglass")
      }.tag(PhoneTab.search)
    }
    .onAppear {
      guard !openedInitialLocation else { return }
      openedInitialLocation = true
      if let place = window.initialPlace { open(place) }
    }
    .onChange(of: path, initial: true) { _, _ in updateTitle() }
    .onChange(of: window.phoneSection) { _, _ in updateTitle() }
  }
  private func updateTitle() {
    let tab = window.phoneSection
    window.place = tab == .browse ? path.last : (tab == .recent ? .recent : nil)
    window.title = window.place?.title ?? (tab == .search ? "搜尋" : "瀏覽")
  }
}

struct PhoneSearchAndAccount: View {
  @Environment(FinderDesktopWindow.self) private var window
  var body: some View {
    Button { window.phoneSection = .search } label: {
      Image(systemName: "magnifyingglass")
    }.accessibilityLabel("搜尋檔案").accessibilityIdentifier("phoneSearch")
    FinderAccountMenu()
  }
}

struct FinderAccountMenu: View {
  @Environment(FinderWorkspace.self) private var work
  var body: some View {
    Menu {
      Button("帳號", systemImage: "person.crop.circle") { work.sheet = .account }
      Button("設定", systemImage: "gearshape") { work.sheet = .settings }
      Divider()
      Button("登出", systemImage: "rectangle.portrait.and.arrow.right", role: .destructive) {
        work.run { try await work.client.logout() }
      }
    } label: {
      NativeAvatarBadge(username: work.user.username, image: work.client.avatarImage, size: 28)
        .frame(minWidth: 44, minHeight: 44)
    }.accessibilityLabel("帳戶選單").accessibilityValue(work.user.username)
      .accessibilityIdentifier("accountMenu")
      .menuOrder(.fixed)
  }
}

struct NativeSearch: View {
  let open: (NativePlace) -> Void
  @Environment(FinderWorkspace.self) private var work
  @State private var query = ""
  @State private var scope = ""
  @State private var rows: [FinderItem] = []
  @State private var busy = false
  @State private var issue = ""
  var body: some View {
    VStack(spacing: 0) {
      Picker("搜尋範圍", selection: $scope) {
        Text("全部來源").tag("")
        ForEach(work.sources) { Text($0.name).tag($0.name) }
      }.pickerStyle(.menu)
      if busy {
        ProgressView().frame(maxHeight: .infinity)
      } else if !issue.isEmpty {
        ContentUnavailableView(issue, systemImage: "exclamationmark.circle")
      } else if rows.isEmpty {
        ContentUnavailableView(query.isEmpty ? "搜尋檔案" : "沒有相符項目", systemImage: "magnifyingglass")
      } else {
        List(rows) { item in
          Button {
            if item.entry.isFolder {
              open(.folder(item.address))
            } else {
              work.inspect(item, in: rows)
            }
          } label: {
            HStack {
              NativeFileIcon(item: item, size: 36)
              VStack(alignment: .leading) {
                Text(item.name)
                Text(item.address.source + item.address.path).font(.caption).foregroundStyle(
                  .secondary)
              }
            }
          }.buttonStyle(FinderFileButton(doubleTap: item.entry.isFolder ? nil : {
            work.openDocument(item, in: rows)
          })).accessibilityIdentifier("hit-" + item.name)
        }
      }
    }.finderDockPane().navigationTitle("搜尋").toolbar { NativeCopyButton(); FinderAccountMenu() }.searchable(text: $query, prompt: "檔案名稱")
      .task(id: [query, scope, String(work.revision)]) {
        let term = query.trimmingCharacters(in: .whitespacesAndNewlines)
        rows = []
        issue = ""
        busy = !term.isEmpty
        guard !term.isEmpty else { return }
        do {
          try await Task.sleep(for: .milliseconds(240))
          try work.checkSession()
          let results = try await work.client.search(
            term, sources: scope.isEmpty ? work.sources.map(\.name) : [scope])
          try work.checkSession()
          rows = results
          busy = false
        } catch {
          if !Task.isCancelled {
            issue = error.localizedDescription
            busy = false
          }
        }
      }
  }
}
