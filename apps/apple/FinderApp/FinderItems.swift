import SwiftUI
import UniformTypeIdentifiers

struct FolderAddress: Hashable, Identifiable {
  let source: String
  let path: String
  var id: Self { self }
  var name: String { path == "/" ? source : (path as NSString).lastPathComponent }
  var parent: Self {
    Self(source: source, path: path == "/" ? "/" : (path as NSString).deletingLastPathComponent)
  }
  func child(_ name: String) -> Self { Self(source: source, path: joined(path, name)) }
  var trail: [Self] {
    var result = [Self(source: source, path: "/")]
    for component in path.split(separator: "/") {
      result.append(result.last!.child(String(component)))
    }
    return result
  }
}
struct FinderItem: Identifiable, Hashable {
  let address: FolderAddress
  let entry: Entry
  var id: FolderAddress { address }
  var name: String { entry.name }
  func actionItems(in items: [FinderItem], selected: Set<FolderAddress>) -> [FinderItem] {
    guard selected.contains(id) else { return [self] }
    let group = items.filter { selected.contains($0.id) }
    return group.contains(where: { $0.id == id }) ? group : [self]
  }
  var type: UTType {
    UTType(mimeType: entry.type) ?? UTType(filenameExtension: (name as NSString).pathExtension)
      ?? .data
  }
  var kind: String {
    if entry.isFolder { return "資料夾" }
    if type.conforms(to: .plainText) { return "純文字文件" }
    if type.conforms(to: .pdf) { return "PDF 文件" }
    if type.conforms(to: .image) { return "影像" }
    if type.conforms(to: .movie) { return "影片" }
    if type.conforms(to: .audio) { return "音訊" }
    return type.localizedDescription ?? "文件"
  }
  var archiveStem: String? { entry.archiveStem }
  var iconName: String { entry.iconName }
  static func folder(_ address: FolderAddress, title: String? = nil) -> FinderItem {
    .init(
      address: address,
      entry: Entry(name: title ?? address.name, type: "directory", size: 0, modified: nil))
  }
}
extension Entry {
  var iconName: String {
    if isFolder { return "finder-folder" }
    if archiveStem != nil { return "zip" }
    let ext = (name as NSString).pathExtension.lowercased()
    if ext == "jpeg" { return "jpg" }
    return [
      "pdf", "mp4", "mov", "dmg", "py", "json", "md", "txt", "jpg", "png", "heic", "mp3",
      "docx", "xlsx", "rtf", "html",
    ].contains(ext) ? ext : "document"
  }
}
struct FinderMark: Decodable {
  let alias: String?
  let source: String, path: String, name: String, type: String
  let size: Int64?, modified: String?, favorite: Bool?, tags: [String]?, opened: Int64?
  var item: FinderItem {
    FinderItem(
      address: FolderAddress(source: source, path: path),
      entry: Entry(name: name, type: type, size: size ?? 0, modified: modified))
  }
}
enum NativePlace: Hashable {
  case folder(FolderAddress)
  case recent
  case tag(String)
  case trash
  var title: String {
    switch self {
    case .folder(let a): a.name
    case .recent: "最近項目"
    case .tag(let name): name
    case .trash: "回收筒"
    }
  }
  var folder: FolderAddress? {
    if case .folder(let a) = self { return a }
    return nil
  }
}
enum FinderMode: String, CaseIterable, Identifiable {
  case icons, list, columns, gallery
  var id: Self { self }
  var title: String {
    switch self {
    case .icons: "圖像"
    case .list: "列表"
    case .columns: "直欄"
    case .gallery: "圖庫"
    }
  }
  var symbol: String {
    switch self {
    case .icons: "square.grid.2x2"
    case .list: "list.bullet"
    case .columns: "rectangle.split.3x1"
    case .gallery: "rectangle.bottomthird.inset.filled"
    }
  }
}
enum FinderOrder: String, CaseIterable, Identifiable {
  case name = "名稱"
  case date = "修改日期"
  case size = "大小"
  case kind = "種類"
  var id: Self { self }
  func ordered(_ files: [FinderItem], reversed: Bool) -> [FinderItem] {
    files.sorted { a, b in
      let result: ComparisonResult
      switch self {
      case .name where a.entry.isFolder != b.entry.isFolder: return a.entry.isFolder
      case .date where a.entry.modified != b.entry.modified:
        result = (a.entry.modified ?? "").compare(b.entry.modified ?? "")
      case .size where a.entry.size != b.entry.size:
        result = a.entry.size < b.entry.size ? .orderedAscending : .orderedDescending
      case .kind where a.kind != b.kind: result = a.kind.localizedStandardCompare(b.kind)
      default: result = a.name.localizedStandardCompare(b.name)
      }
      if result == .orderedSame { return a.address.path < b.address.path }
      return reversed ? result == .orderedDescending : result == .orderedAscending
    }
  }
}
enum FinderFormat {
  static func bytes(_ size: Int64) -> String {
    size == 0 ? "0 byte" : ByteCountFormatter.string(fromByteCount: size, countStyle: .file)
  }
  private static let fractional = Date.ISO8601FormatStyle(includingFractionalSeconds: true)
  private static let seconds = Date.ISO8601FormatStyle()
  static func date(_ raw: String?) -> String {
    guard let raw, let date = (try? fractional.parse(raw)) ?? (try? seconds.parse(raw)) else {
      return "—"
    }
    return DateFormatter.localizedString(from: date, dateStyle: .short, timeStyle: .short)
  }
  static let colors: [(String, Color)] = [
    ("紅色", .red), ("橙色", .orange), ("黃色", .yellow), ("綠色", .green), ("藍色", .blue), ("紫色", .purple),
    ("灰色", .gray),
  ]
}
struct NativeFileIcon: View {
  let item: FinderItem
  let size: CGFloat
  @Environment(FinderClient.self) private var client
  @State private var thumbnail: UIImage?
  var body: some View {
    Group {
      if let thumbnail {
        Image(uiImage: thumbnail).resizable().scaledToFit()
      } else {
        Image("File-" + item.iconName).resizable().interpolation(.high).scaledToFit()
      }
    }
    .frame(width: size, height: size).accessibilityHidden(true)
    .task(id: item) {
      thumbnail = nil
      guard item.archiveStem == nil, item.type.conforms(to: .image) else { return }
      let image = try? await client.thumbnail(item)
      if !Task.isCancelled { thumbnail = image }
    }
  }
}
extension FileRights {
  var readOnly: Bool { create != true && modify != true && delete != true }
}
