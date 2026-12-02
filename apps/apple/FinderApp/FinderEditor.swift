import SwiftUI

enum Action: String, Identifiable {
  case newFolder = "新增資料夾"
  case newFile = "新增檔案"
  case rename = "重新命名"
  case copy = "複製"
  case move = "搬移"
  case restore = "還原"
  case purge = "永久清理"
  var id: Self { self }
}

struct Editor: Identifiable {
  let id = UUID()
  let action: Action
  var entry: Entry?
  var trash: Removed?
  var initial = ""
}

func joined(_ parent: String, _ name: String) -> String {
  (parent == "/" ? "/" : parent + "/") + name
}

struct EditSheet: View {
  let editor: Editor
  let sources: [String]
  let originalSource: String
  let perform: (String, String, UUID) async throws -> Void
  @Environment(\.dismiss) private var dismiss
  @State private var value: String
  @State private var source: String
  @State private var requestID = UUID()
  @State private var error = ""
  @State private var busy = false
  @FocusState private var nameFocused: Bool
  @State private var choosingFolder = false
  @State private var changingName = false

  init(
    _ editor: Editor, sources: [String], source: String,
    perform: @escaping (String, String, UUID) async throws -> Void
  ) {
    self.editor = editor
    self.sources = sources
    self.originalSource = source
    self.perform = perform
    _value = State(initialValue: editor.initial)
    _source = State(initialValue: source)
  }
  private func submit() {
    guard !busy, !value.isEmpty || editor.action == .purge else { return }
    busy = true
    Task {
      defer { busy = false }
      do {
        try await perform(source, value, requestID)
        dismiss()
      } catch { self.error = error.localizedDescription }
    }
  }
  var body: some View {
    NavigationStack {
      Form {
        if editor.action == .move || editor.action == .copy {
          Picker("目的來源", selection: $source) { ForEach(sources, id: \.self) { Text($0) } }
        }
        if editor.action == .purge {
          if let item = editor.trash {
            Text(item.source + item.originalPath)
            Text(ByteCountFormatter.string(fromByteCount: item.size, countStyle: .file))
          }
          Text("清理後無法從回收筒還原。")
        } else {
          TextField(
            [.copy, .move, .restore].contains(editor.action) ? "完整目的路徑（包括檔名）" : "名稱", text: $value
          )
          .textInputAutocapitalization(.never).autocorrectionDisabled()
          .focused($nameFocused).submitLabel(.done)
          .onAppear { if UIDevice.current.userInterfaceIdiom == .pad { nameFocused = true } }
          .onSubmit { if UIDevice.current.userInterfaceIdiom == .pad { submit() } }
        }
        if editor.action == .restore {
          Button("改新名稱還原") { changingName.toggle() }
          if changingName {
            TextField(
              "新檔名",
              text: Binding(
                get: { (value as NSString).lastPathComponent },
                set: { newName in
                  guard !newName.contains("/") else { return }
                  value = joined((value as NSString).deletingLastPathComponent, newName)
                })
            ).textInputAutocapitalization(.never).autocorrectionDisabled()
          }
          Button("揀選另一個位置") { choosingFolder = true }
        }
        if !error.isEmpty { Text(error).foregroundStyle(.red) }
      }
      .navigationTitle(editor.action.rawValue).navigationBarTitleDisplayMode(.inline)
      .toolbar {
        ToolbarItem(placement: .cancellationAction) {
          Button("取消") { dismiss() }.keyboardShortcut(
            UIDevice.current.userInterfaceIdiom == .pad ? .cancelAction : nil
          ).disabled(busy)
        }
        ToolbarItem(placement: .confirmationAction) {
          Button(
            editor.action == .purge ? "永久清理" : "完成",
            role: editor.action == .purge ? .destructive : nil
          ) { submit() }
          .keyboardShortcut(
            UIDevice.current.userInterfaceIdiom == .pad && editor.action != .purge
              ? .defaultAction : nil
          )
          .disabled(busy || (value.isEmpty && editor.action != .purge))
        }
      }
      .onChange(of: value) { _, _ in requestID = UUID() }
      .onChange(of: source) { _, _ in requestID = UUID() }
    }.presentationDetents([.medium, .large])
      .sheet(isPresented: $choosingFolder) {
        DestinationPicker(
          title: "還原位置", sources: [originalSource],
          initial: FolderAddress(source: originalSource, path: "/")
        ) { folder in
          let name = (value as NSString).lastPathComponent
          value =
            folder.child(name.isEmpty ? (editor.initial as NSString).lastPathComponent : name).path
          error = ""
        }
      }
  }
}
