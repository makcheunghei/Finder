import SwiftUI

struct TrashScreen: View {
  var history: PadHistory? = nil
  @Environment(FinderWorkspace.self) private var work
  @State private var editor: Editor?
  @State private var source = ""
  @State private var selection = Set<String>()
  @State private var selecting = false
  @State private var keyboard = PadSelection<String>()
  @State private var confirmPurge = false
  @State private var confirmEmpty = false
  @State private var message = ""
  private var items: [Removed] { work.removed.filter { source.isEmpty || $0.source == source } }
  private var selected: [Removed] { items.filter { selection.contains($0.id) } }
  var body: some View {
    VStack(spacing: 0) {
      HStack {
        Menu {
          Picker("來源", selection: $source) {
            Text("全部來源").tag("")
            ForEach(work.sources) { Text($0.name).tag($0.name) }
          }
        } label: {
          Label(source.isEmpty ? "全部來源" : source, systemImage: "externaldrive")
        }
        Spacer()
        if items.contains(where: { work.rights($0.source)?.delete == true }) {
          Menu {
            Button("清空回收筒…", role: .destructive) { confirmEmpty = true }
          } label: {
            Image(systemName: "ellipsis.circle")
          }.accessibilityLabel("回收筒動作")
        }
        Button(selecting ? "完成選取" : "選取") {
          selecting.toggle()
          selection = []
        }.disabled(items.isEmpty)
      }.padding(.horizontal).frame(minHeight: 44)
      Text("共 \(items.count) 個項目 · \(FinderFormat.bytes(items.reduce(0){$0+$1.size})) · 保留至手動清理")
        .font(.footnote).foregroundStyle(.secondary).frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal)
      if !message.isEmpty {
        Text(message).font(.footnote).foregroundStyle(.secondary).padding(.horizontal)
          .accessibilityIdentifier("restoreNotice")
      }
      if items.isEmpty {
        ContentUnavailableView("回收筒是空的", systemImage: "trash")
      } else {
        ScrollViewReader { list in
          List(items) { item in
            Button {
              if selecting {
                keyboard = PadSelection(cursor: item.id, anchor: item.id)
                if selection.contains(item.id) {
                  selection.remove(item.id)
                } else {
                  selection.insert(item.id)
                }
              } else if work.rights(item.source)?.create == true {
                edit(item, .restore)
              }
            } label: {
              HStack(spacing: 12) {
                if selecting {
                  Image(
                    systemName: selection.contains(item.id) ? "checkmark.circle.fill" : "circle")
                }
                Image(systemName: item.isDir ? "folder" : "doc").foregroundStyle(.secondary)
                VStack(alignment: .leading, spacing: 4) {
                  Text((item.originalPath as NSString).lastPathComponent)
                  Text(item.source + item.originalPath).font(.caption).foregroundStyle(.secondary)
                  Text(FinderFormat.date(item.deletedAt) + " · " + FinderFormat.bytes(item.size))
                    .font(.caption2).foregroundStyle(.secondary)
                }
                Spacer(minLength: 0)
              }.frame(maxWidth: .infinity, alignment: .leading).contentShape(Rectangle())
            }.buttonStyle(.plain).accessibilityIdentifier(
              "trash-" + (item.originalPath as NSString).lastPathComponent
            )
            .accessibilityAddTraits(selection.contains(item.id) ? .isSelected : [])
            .contextMenu { rowActions(item) }.swipeActions(allowsFullSwipe: false) {
              rowActions(item)
            }
          }.listStyle(.plain).refreshable { await work.loadTrash() }
            .onChange(of: keyboard.cursor) { _, id in
              if history != nil, let id { list.scrollTo(id) }
            }
        }
      }
      if selecting {
        HStack {
          Button(selected.count == items.count ? "取消全選" : "全選") {
            selection = selected.count == items.count ? [] : Set(items.map(\.id))
          }
          Spacer()
          Button("放回原處") { batch(purge: false) }.disabled(
            selected.isEmpty || !selected.allSatisfy { work.rights($0.source)?.create == true })
          Spacer()
          Button("永久清理", role: .destructive) { confirmPurge = true }.disabled(
            selected.isEmpty || !selected.allSatisfy { work.rights($0.source)?.delete == true })
        }.padding()
      }
    }.finderDockPane().padKeys(
      active: history?.obscured == false && work.browserKeysAvailable && editor == nil
        && !confirmEmpty && !confirmPurge
    ) {
      var keys = (history?.keys ?? []) + [work.undoDeletionKey]
      if let closePanel = work.transferPanelCloseKey { keys.append(closePanel) }
      if !items.isEmpty {
        for (input, step, title) in [
          (UIKeyCommand.inputUpArrow, -1, "向上"), (UIKeyCommand.inputDownArrow, 1, "向下"),
        ] {
          for extending in [false, true] {
            keys.append(
              PadKey(title + (extending ? "延伸選取" : "選取"), input, extending ? .shift : []) {
                selecting = true
                selection = keyboard.move(
                  by: step, extending: extending, through: items, selected: selection)
              })
          }
        }
        keys.append(
          PadKey("全選回收筒項目", "a", .command) {
            selecting = true
            keyboard = PadSelection(cursor: items.last?.id, anchor: items.first?.id)
            selection = Set(items.map(\.id))
          })
      }
      if selecting {
        if work.transferPanelCloseKey == nil {
          keys.append(
            PadKey("取消選取", UIKeyCommand.inputEscape) {
              selecting = false
              selection = []
            })
        }
        if !selected.isEmpty && selected.allSatisfy({ work.rights($0.source)?.create == true }) {
          keys.append(PadKey("放回原處", "\u{8}", .command) { batch(purge: false) })
        }
      }
      return keys
    }.onChange(of: selecting) { _, active in if !active { keyboard = PadSelection() } }
      .navigationTitle("回收筒").toolbar {
        if UIDevice.current.userInterfaceIdiom != .pad { NativeCopyButton(); PhoneSearchAndAccount() }
      }.task { await work.loadTrash() }
      .onChange(of: source) { _, _ in selection = [] }
      .sheet(item: $editor) { spec in
        if let item = spec.trash {
          EditSheet(spec, sources: [], source: item.source) { _, path, id in
            if spec.action == .purge {
              try await work.copies.submit(
                "purge", [["trashId": item.trashId]],
                options: ["confirmed": true, "requestId": id.uuidString])
            } else {
              try await restore(item, path: path, id: id)
              message = "已還原至 " + item.source + path + "。舊分享連結保持停用。"
            }
            await work.changed()
          }
        }
      }
      .confirmationDialog(
        "永久清理所選來源的所有回收筒項目？", isPresented: $confirmEmpty, titleVisibility: .visible
      ) {
        Button("清空回收筒", role: .destructive) {
          work.run {
            try await work.copies.submit(
              "empty", [], options: ["source": source, "confirmed": true])
          }
        }
        Button("取消", role: .cancel) {}
      } message: {
        Text("確認後才移入的項目會保留。清理後無法還原。")
      }
      .confirmationDialog(
        "永久清理所選的 \(selected.count) 個項目？", isPresented: $confirmPurge, titleVisibility: .visible
      ) {
        Button("永久清理", role: .destructive) { batch(purge: true) }
        Button("取消", role: .cancel) {}
      } message: {
        Text("清理後無法從回收筒還原。")
      }
  }
  @ViewBuilder private func rowActions(_ item: Removed) -> some View {
    if work.rights(item.source)?.create == true { Button("放回原處") { edit(item, .restore) } }
    if work.rights(item.source)?.delete == true {
      Button("永久清理…", role: .destructive) { edit(item, .purge) }
    }
  }
  private func edit(_ item: Removed, _ action: Action) {
    editor = Editor(action: action, trash: item, initial: item.originalPath)
  }
  private func restore(_ item: Removed, path: String, id: UUID) async throws {
    try await work.copies.waitForJob(
      work.copies.submit(
        "restore", [["trashId": item.id, "toPath": path]], options: ["requestId": id.uuidString]))
  }
  private func batch(purge: Bool) {
    let targets = selected.map { ["trashId": $0.id] }
    work.run {
      try await work.copies.submit(
        purge ? "purge" : "restore", targets, options: ["confirmed": purge])
      selection = []
      selecting = false
      message = "已提交 " + String(targets.count) + " 個項目，可在「檔案工作」查看結果。"
    }
  }
}
