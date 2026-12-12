import SwiftUI

@MainActor private struct FinderMenuCommand {
  let title: String
  var symbol: String? = nil
  var color: Color? = nil
  var destructive = false
  let action: () -> Void

  func element(when available: @escaping () -> Bool) -> UIAction {
    var image = symbol.flatMap { UIImage(systemName: $0) }
    if let color { image = image?.withTintColor(UIColor(color), renderingMode: .alwaysOriginal) }
    return UIAction(title: title, image: image, attributes: destructive ? .destructive : []) { _ in
      if available() { action() }
    }
  }
  @ViewBuilder var button: some View {
    Button(role: destructive ? .destructive : nil, action: action) {
      if let symbol {
        if let color { Label(title, systemImage: symbol).foregroundStyle(color) }
        else { Label(title, systemImage: symbol) }
      } else { Text(title) }
    }
  }
  static func tags(for items: [FinderItem], work: FinderWorkspace) -> [Self] {
    FinderFormat.colors.map { name, color in
      let present = items.allSatisfy { work.mark($0)?.tags?.contains(name) == true }
      return Self(title: name, symbol: present ? "checkmark.circle.fill" : "circle.fill", color: color) {
        guard work.allows(items, \.modify) else { return }
        work.run {
          try await work.setTag(name, enabled: !present, for: items)
          await work.loadMarks()
        }
      }
    }
  }
}

struct TagActions: View {
  let items: [FinderItem]
  init(item: FinderItem) { items = [item] }
  init(items: [FinderItem]) { self.items = items }
  @Environment(FinderWorkspace.self) private var work
  var body: some View {
    ForEach(FinderMenuCommand.tags(for: items, work: work), id: \.title) { $0.button }
  }
}

@MainActor private struct FinderItemMenu {
  enum Entry {
    case command(FinderMenuCommand)
    case submenu(String, [FinderMenuCommand])
    var title: String {
      switch self {
      case .command(let action): action.title
      case .submenu(let title, _): title
      }
    }
    @MainActor func element(when available: @escaping () -> Bool) -> UIMenuElement {
      switch self {
      case .command(let action): action.element(when: available)
      case .submenu(let title, let commands):
        UIMenu(title: title, children: commands.map { $0.element(when: available) })
      }
    }
  }
  let item: FinderItem, sequence: [FinderItem], open: (FinderItem) -> Void
  let selection: Set<FolderAddress>, work: FinderWorkspace
  var groupActions = false
  var entries: [Entry] {
    var entries: [Entry] = []
    func add(_ title: String, symbol: String? = nil, destructive: Bool = false, _ action: @escaping () -> Void) {
      entries.append(.command(FinderMenuCommand(title: title, symbol: symbol, destructive: destructive, action: action)))
    }
    let batch = item.actionItems(in: sequence, selected: selection)
    let single = batch.count == 1 || !groupActions
    let operationItems = groupActions ? batch : [item]
    let rights = work.rights(item.address.source)
    let canCreate = work.sources.contains { $0.permissions.create == true }
    if single {
      if let stem = item.archiveStem {
        if rights?.download == true {
          add("預覽壓縮檔", symbol: "eye") { work.inspect(item, in: sequence) }
          if rights?.create == true {
            add("解壓縮至目前位置") { work.run { try await work.extract(item, into: item.address.parent) } }
            add("解壓縮至「\(stem)」") { work.run { try await work.extract(item) } }
          }
          if canCreate { add("選擇位置…") { work.sheet = .extract(item) } }
        }
      } else {
        add(item.entry.isFolder ? "打開" : "打開預覽視窗") { open(item) }
      }
      add("取得資料", symbol: "info.circle") { work.sheet = .info(item) }
    }
    let preview = item.entry.isFolder
      ? (groupActions ? batch.first(where: { !$0.entry.isFolder }) : nil) : item
    if let preview, preview.archiveStem == nil || work.allows([preview], \.download) {
      add("快速查看") { work.inspect(preview, in: groupActions && batch.count > 1 ? batch : sequence) }
    }
    if single && item.entry.isFolder {
      let favorite = work.favorite(item)
      add(favorite ? "從喜好項目移除" : "加入喜好項目") {
        work.setFavorite(item, enabled: !favorite)
      }
    }
    if single && rights?.modify == true {
      add("重新命名") { work.rename(item) }
    }
    let canDownload = work.allows(operationItems, \.download)
    let canMove = work.allows(operationItems, \.modify)
    if canMove { entries.append(.submenu("標籤", FinderMenuCommand.tags(for: operationItems, work: work))) }
    if canDownload || (groupActions && canMove) {
      add("複製") { work.clipboard = operationItems }
    }
    if canDownload && canCreate {
      add("複製至…") { work.sheet = .destination(operationItems, true) }
    }
    if canMove && canCreate {
      add("搬移至…") { work.sheet = .destination(operationItems, false) }
    }
    if canDownload && work.allows(operationItems, \.create) {
      add("製作副本") { work.duplicate(operationItems) }
      if operationItems.allSatisfy({ $0.address.source == item.address.source }) {
        add("壓縮成 ZIP") { work.archive(operationItems) }
      }
    }
    if single && work.user.permissions?.share == true { add("分享連結…") { work.shareLink(item) } }
    if work.canExport(batch) { add("下載或分享") { work.export(batch) } }
    if work.allows(batch, \.delete) {
      add("移到回收筒", destructive: true) { work.remove(batch) }
    }
    return entries
  }
}
struct ItemActions: View {
  let item: FinderItem, sequence: [FinderItem], open: (FinderItem) -> Void
  var selection: Set<FolderAddress> = []
  var groupActions = false
  @Environment(FinderWorkspace.self) private var work
  var body: some View {
    let model = FinderItemMenu(
      item: item, sequence: sequence, open: open, selection: selection, work: work,
      groupActions: groupActions)
    ForEach(model.entries, id: \.title) { entry in
      switch entry {
      case .command(let action): action.button
      case .submenu(let title, let actions):
        Menu(title) { ForEach(actions, id: \.title) { $0.button } }
      }
    }
  }
}
struct ItemInfo: View {
  let item: FinderItem
  @Environment(FinderWorkspace.self) private var work
  @Environment(\.dismiss) private var dismiss
  var body: some View {
    NavigationStack {
      Form {
        HStack {
          NativeFileIcon(item: item, size: 64)
          VStack(alignment: .leading) {
            Text(item.name).font(.headline).accessibilityIdentifier("itemInfoName")
            Text(item.kind).foregroundStyle(.secondary)
          }
        }
        Section("資料") {
          LabeledContent("位置", value: item.address.source + item.address.path)
          LabeledContent("大小", value: "\(item.entry.size) byte")
          LabeledContent("種類", value: item.entry.type)
          if item.entry.created != nil {
            LabeledContent("製作日期", value: FinderFormat.date(item.entry.created))
          }
          LabeledContent("修改日期", value: FinderFormat.date(item.entry.modified))
          if let r = work.rights(item.address.source) {
            LabeledContent(
              "權限",
              value: [
                r.view == true ? "檢視" : nil, r.create == true ? "新增" : nil,
                r.modify == true ? "修改" : nil, r.delete == true ? "刪除" : nil,
                r.download == true ? "下載" : nil,
              ].compactMap { $0 }.joined(separator: "、"))
          }
        }
        if let tags = work.mark(item)?.tags, !tags.isEmpty {
          LabeledContent("標籤", value: tags.joined(separator: "、"))
        }
      }.navigationTitle("取得資料").navigationBarTitleDisplayMode(.inline).toolbar {
        Button("完成") { dismiss() }
      }
    }
    .padKeys(active: true) {
      [PadKey("關閉取得資料", UIKeyCommand.inputEscape) { dismiss() }]
    }
    .presentationDetents([.medium, .large])
  }
}
struct FinderGallery: View {
  let items: [FinderItem], selected: FinderItem?, selection: Set<FolderAddress>,
    select: (FinderItem) -> Void,
    open: (FinderItem) -> Void
  @Environment(FinderWorkspace.self) private var work
  @State private var zoomed = false
  var selecting: Bool = false
  var selectForPointer: (FinderItem) -> Void = { _ in }
  var keyboardReveal: FolderAddress?
  var body: some View {
    GeometryReader { g in
      HStack(spacing: 0) {
        VStack(spacing: 0) {
          if let selected {
            if selected.entry.isFolder {
              Button {
                open(selected)
              } label: {
                NativeFileIcon(item: selected, size: 180).frame(
                  maxWidth: .infinity, maxHeight: .infinity)
              }.buttonStyle(.plain).accessibilityLabel("打開" + selected.name)
            } else {
              PreviewBody(file: selected, inline: true, zoomed: $zoomed).id(selected.id).padding(18)
              if g.size.width <= 550 { Button("快速查看") { work.inspect(selected, in: items) } }
            }
          }
          ScrollViewReader { strip in
            ScrollView(.horizontal) {
              LazyHStack(spacing: 8) {
                ForEach(items) { item in
                  Button {
                    select(item)
                  } label: {
                    NativeFileIcon(item: item, size: 50).padding(3).background(
                      selection.contains(item.id) || item.id == selected?.id
                        ? Color.primary.opacity(0.13) : .clear,
                      in: RoundedRectangle(cornerRadius: 8))
                  }
                  .buttonStyle(.plain).accessibilityLabel(item.name).accessibilityIdentifier(
                    "entry-" + item.name
                  )
                  .accessibilityAddTraits(selection.contains(item.id) ? .isSelected : [])
                  .id(item.id).finderCellBounds(item.id)
                  .simultaneousGesture(TapGesture(count: 2).onEnded { if !selecting { open(item) } })
                  .finderItemDrag(item, selected: selection, sequence: items, work: work,
                    pointerHighlight: !selection.contains(item.id) && item.id != selected?.id,
                    selectForPointer: { selectForPointer(item) }) {
                    open(item)
                  }
                  .contextMenu {
                    ItemActions(item: item, sequence: items, open: open, selection: selection, groupActions: true)
                  }
                }
              }.padding(.horizontal, 12)
            }.finderMarqueeArea().onChange(of: keyboardReveal) { _, id in
              if let id { strip.scrollTo(id) }
            }
          }.frame(height: 74)
        }
        if g.size.width > 550, let selected {
          Divider()
          GalleryInspector(item: selected, sequence: items, open: open).frame(width: g.size.width > 800 ? 228 : 180)
        }
      }
    }
  }
}
private struct GalleryInspector: View {
  let item: FinderItem, sequence: [FinderItem], open: (FinderItem) -> Void
  @Environment(FinderWorkspace.self) private var work
  var body: some View {
    ScrollView {
      VStack(alignment: .leading, spacing: 12) {
        HStack {
          NativeFileIcon(item: item, size: 44)
          VStack(alignment: .leading, spacing: 3) {
            Text(item.name).font(.headline).lineLimit(3)
            Text(item.kind).font(.caption).foregroundStyle(.secondary)
          }
        }
        Divider()
        Text("資料").font(.subheadline.bold())
        LabeledContent("大小", value: FinderFormat.bytes(item.entry.size))
        LabeledContent("修改日期", value: FinderFormat.date(item.entry.modified))
        Divider()
        Text("標籤").font(.subheadline.bold())
        if let tags = work.mark(item)?.tags, !tags.isEmpty { Text(tags.joined(separator: "、")) }
        if work.rights(item.address.source)?.modify == true {
          Menu("加入標籤…") { TagActions(item: item) }
        }
        Divider()
        Button(item.entry.isFolder ? "打開資料夾" : "打開預覽視窗") { open(item) }
        if !item.entry.isFolder { Button("快速查看") { work.inspect(item, in: sequence) } }
      }.font(.caption).padding(14).frame(maxWidth: .infinity, alignment: .leading)
    }.background(FinderSurface.sidebar.opacity(0.35))
  }
}
struct FinderColumns: View {
  let folder: FolderAddress, current: [FinderItem], selected: FinderItem?,
    selection: Set<FolderAddress>, order: FinderOrder,
    reversed: Bool
  var selecting: Bool = false
  let open: (NativePlace) -> Void, select: (FinderItem) -> Void, present: (FinderItem) -> Void
  var selectForPointer: (FinderItem) -> Void = { _ in }
  var keyboardReveal: FolderAddress?
  @Environment(FinderWorkspace.self) private var work
  @Environment(\.accessibilityReduceMotion) private var reduceMotion
  var body: some View {
    ScrollViewReader { proxy in
      ScrollView(.horizontal) {
        HStack(spacing: 0) {
          ForEach(folder.trail) { part in
            DirectoryColumn(
              part: part, folder: folder, current: current, selected: selected,
              selection: selection, order: order,
              reversed: reversed, selecting: selecting, open: open, select: select, present: present,
              selectForPointer: selectForPointer, keyboardReveal: keyboardReveal
            )
            .frame(width: 218).id(part)
            Divider()
          }
          if let selected, !selected.entry.isFolder {
            GalleryInspector(item: selected, sequence: current, open: present).frame(width: 218).id("inspector")
          }
        }.frame(maxHeight: .infinity, alignment: .leading)
      }.onAppear { proxy.scrollTo(folder, anchor: .trailing) }.onChange(of: folder) { _, new in
        withAnimation(reduceMotion ? nil : .easeOut(duration: 0.2)) {
          proxy.scrollTo(new, anchor: .trailing)
        }
      }
      .onChange(of: selected?.id) { _, id in
        if id != nil && selection.count == 1 {
          withAnimation(reduceMotion ? nil : .easeOut(duration: 0.2)) {
            proxy.scrollTo("inspector", anchor: .trailing)
          }
        }
      }
    }
  }
}
private struct DirectoryColumn: View {
  let part: FolderAddress, folder: FolderAddress, current: [FinderItem], selected: FinderItem?,
    selection: Set<FolderAddress>,
    order: FinderOrder, reversed: Bool
  var selecting: Bool = false
  let open: (NativePlace) -> Void, select: (FinderItem) -> Void, present: (FinderItem) -> Void
  let selectForPointer: (FinderItem) -> Void
  let keyboardReveal: FolderAddress?
  @Environment(FinderWorkspace.self) private var work
  @State private var ancestors: [FinderItem] = []
  @State private var issue = ""
  var body: some View {
    let items = part == folder ? current : order.ordered(ancestors, reversed: reversed)
    ScrollViewReader { column in
      ScrollView {
        LazyVStack(spacing: 0) {
          ForEach(items) { f in
            let active = selection.contains(f.id) || folder.trail.dropFirst().contains(f.address)
            let pick = {
              if selecting && part == folder {
                select(f)
              } else if f.entry.isFolder {
                open(.folder(f.address))
              } else if part == folder {
                select(f)
              } else {
                work.openDocument(f, in: items)
              }
            }
            Button(action: pick) {
              HStack(spacing: 6) {
                NativeFileIcon(item: f, size: 21)
                Text(f.name).lineLimit(1).truncationMode(.middle)
                Spacer()
                if f.entry.isFolder { Image(systemName: "chevron.forward").font(.caption2) }
              }
              .font(.subheadline).padding(.horizontal, 6).frame(minHeight: 36).contentShape(
                Rectangle()
              ).foregroundStyle(active ? Color.white : .primary)
              .background(
                active ? Color.accentColor : .clear, in: RoundedRectangle(cornerRadius: 5))
            }.buttonStyle(.plain).accessibilityLabel(f.name).accessibilityIdentifier(
              "entry-" + f.name
            )
            .accessibilityAddTraits(active ? .isSelected : [])
            .id(f.id).finderCellBounds(f.id)
            .simultaneousGesture(TapGesture(count: 2).onEnded {
              if !selecting && !f.entry.isFolder { present(f) }
            })
            .finderItemDrag(f, selected: selection, sequence: items, work: work,
              pointerHighlight: !active,
              selectForPointer: part == folder ? { selectForPointer(f) } : nil) {
              open(.folder(f.address))
            }
            .contextMenu {
              ItemActions(item: f, sequence: items, open: present, selection: selection, groupActions: true)
            }
            .columnFolderTouchGrip(f, work: work, tap: pick) { available in
              let model = FinderItemMenu(item: f, sequence: items, open: present, selection: selection,
                work: work, groupActions: true)
              return UIMenu(children: model.entries.map { $0.element(when: available) })
            }
          }
          if !issue.isEmpty { Text(issue).font(.caption).foregroundStyle(.secondary) }
        }.padding(4)
      }.finderFolderDrop(part, work: work).finderMarqueeArea(part == folder).onChange(
          of: keyboardReveal
        ) { _, id in
        if part == folder, let id { column.scrollTo(id) }
      }
    }.frame(maxHeight: .infinity).accessibilityIdentifier("column-" + part.path)
      .task(id: [part.path, folder.path, String(work.revision)]) {
        guard part != folder else { return }
        do {
          let files = try await work.client.contents(part)
          try Task.checkCancellation()
          ancestors = files
          issue = ""
        } catch { if !Task.isCancelled { issue = error.localizedDescription } }
      }
  }
}
