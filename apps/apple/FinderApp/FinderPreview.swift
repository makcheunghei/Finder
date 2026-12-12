import AVKit
import ImageIO
import PDFKit
import QuickLook
import SwiftUI
import UniformTypeIdentifiers

struct DocumentWindow: View {
  let window: FinderDesktopWindow
  let file: FinderItem
  let movementLimit: CGSize
  @Environment(FinderWorkspace.self) private var work
  @State private var zoomed = false

  var body: some View {
    VStack(spacing: 0) {
      HStack(spacing: 2) {
        Button { work.desktop.close(window) } label: {
          Image(systemName: "xmark.circle.fill").foregroundStyle(.red)
            .frame(width: 44, height: 44).contentShape(Rectangle())
        }.accessibilityLabel("關閉預覽視窗").accessibilityIdentifier("closePreviewWindow")
        Button { work.desktop.minimise() } label: {
          Image(systemName: "minus.circle.fill").foregroundStyle(.orange)
            .frame(width: 44, height: 44).contentShape(Rectangle())
        }.accessibilityLabel("縮小預覽視窗").accessibilityIdentifier("minimisePreviewWindow")
        Text(file.name).font(.headline).lineLimit(1).truncationMode(.middle)
          .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
          .overlay {
            if movementLimit != .zero {
              PreviewTitleDrag { delta in
                let start = window.boundedOffset(window.previewOffset, in: movementLimit)
                window.previewOffset = window.boundedOffset(
                  CGSize(width: start.width + delta.x, height: start.height + delta.y),
                  in: movementLimit)
              }.accessibilityHidden(true)
            }
          }
          .accessibilityAddTraits(.isHeader).accessibilityIdentifier("previewWindowTitle")
        Button { work.inspect(file, in: window.sequence) } label: {
          Image(systemName: "eye").frame(width: 44, height: 44).contentShape(Rectangle())
        }.accessibilityLabel("快速查看").accessibilityIdentifier("windowQuickLook")
      }.buttonStyle(.plain).padding(.horizontal, 6).background(.bar)
      Divider()
      PreviewBody(file: file, inline: false, zoomed: $zoomed)
    }
    .background(Color(uiColor: .systemBackground))
    .padKeys(active: work.desktop.previewID == window.id && work.preview == nil && work.sheet == nil) {
      [
        PadKey("縮小預覽視窗", UIKeyCommand.inputEscape) { work.desktop.minimise() },
        PadKey("快速查看", " ") { work.inspect(file, in: window.sequence) },
        PadKey("新增分頁", "t", .command) { work.desktop.newTab() },
      ]
    }
  }
}

// Measure the gesture in the scene window, which stays stationary as the document moves.
private struct PreviewTitleDrag: UIViewRepresentable {
  let moved: (CGPoint) -> Void
  final class Handle: UIView {
    var moved: ((CGPoint) -> Void)?
    override init(frame: CGRect) {
      super.init(frame: frame)
      let pan = UIPanGestureRecognizer(target: self, action: #selector(drag(_:)))
      pan.maximumNumberOfTouches = 1
      pan.allowedScrollTypesMask = []
      addGestureRecognizer(pan)
    }
    required init?(coder: NSCoder) { nil }
    @objc private func drag(_ pan: UIPanGestureRecognizer) {
      guard let window, pan.state == .changed || pan.state == .ended else { return }
      moved?(pan.translation(in: window))
      pan.setTranslation(.zero, in: window)
    }
  }
  func makeUIView(context: Context) -> Handle { Handle() }
  func updateUIView(_ view: Handle, context: Context) { view.moved = moved }
}

struct NativeQuickLook: View {
  let choice: PreviewSelection
  @State private var index: Int
  @State private var info = false
  @State private var chrome = true
  @State private var zoomed = false
  @State private var export: ExportItem?
  @State private var problem: String?
  @Environment(\.dismiss) private var dismiss
  @Environment(FinderWorkspace.self) private var work
  init(choice: PreviewSelection) {
    self.choice = choice
    _index = State(initialValue: choice.index)
  }
  private var file: FinderItem { choice.items[index] }
  private func step(_ delta: Int) {
    let n = index + delta
    if choice.items.indices.contains(n) {
      index = n
      zoomed = false
      chrome = true
    }
  }
  var body: some View {
    if let stem = file.archiveStem {
      ArchivePreview(file: file, stem: stem, step: step)
        .id(file.id)
        .presentationBackground(.clear)
    } else {
      standardPreview
    }
  }
  private var standardPreview: some View {
    VStack(spacing: 0) {
      if chrome {
        HStack {
          Button("完成") { dismiss() }.accessibilityIdentifier("previewDone")
          Spacer()
          VStack(spacing: 2) {
            Text(file.name).font(.headline).lineLimit(1).truncationMode(.middle)
            Text("\(index+1) / \(choice.items.count)").font(.caption2).foregroundStyle(.secondary)
          }
          Spacer()
          Button {
            dismiss()
            work.openDocument(file, in: choice.items)
          } label: {
            Image(systemName: "macwindow.badge.plus").frame(minWidth: 44, minHeight: 44)
              .contentShape(Rectangle())
          }.accessibilityLabel("打開預覽視窗").accessibilityIdentifier("openIndependentPreview")
          Button {
            info = true
          } label: {
            Image(systemName: "info.circle")
          }.accessibilityLabel("取得資料")
          Menu {
            if work.rights(file.address.source)?.download == true {
              Button("下載或分享") {
                let item = file
                Task {
                  do {
                    try work.checkSession()
                    let url = try await work.client.temporaryFile(item, forExport: true)
                    guard work.isCurrent && !Task.isCancelled else {
                      try? FileManager.default.removeItem(at: url.deletingLastPathComponent())
                      return
                    }
                    export = ExportItem(url: url)
                  } catch { if work.isCurrent { problem = error.localizedDescription } }
                }
              }
            }
            if work.rights(file.address.source)?.modify == true {
              Button("重新命名") {
                dismiss()
                work.rename(file)
              }
            }
            if work.rights(file.address.source)?.delete == true {
              Button("移到回收筒", role: .destructive) {
                dismiss()
                work.remove([file])
              }
            }
          } label: {
            Image(systemName: "ellipsis.circle")
          }.accessibilityLabel("預覽動作")
        }.padding(.horizontal).frame(minHeight: 48)
        Divider()
      }
      PreviewBody(file: file, inline: false, zoomed: $zoomed).id(file.id)
        .simultaneousGesture(
          DragGesture(minimumDistance: 44).onEnded { v in
            guard file.type.conforms(to: .image), !zoomed,
              abs(v.translation.width) > 1.6 * abs(v.translation.height)
            else { return }
            step(v.translation.width < 0 ? 1 : -1)
          }
        )
        .onTapGesture { if file.type.conforms(to: .image) && !zoomed { chrome.toggle() } }
      if chrome {
        Divider()
        HStack {
          Button {
            step(-1)
          } label: {
            Label("上一個檔案", systemImage: "chevron.backward").frame(minHeight: 44)
          }.disabled(index == 0)
          Spacer(minLength: 12)
          Button {
            step(1)
          } label: {
            HStack(spacing: 5) {
              Text("下一個檔案")
              Image(systemName: "chevron.forward")
            }.frame(minHeight: 44)
          }.disabled(index + 1 == choice.items.count)
        }.font(.subheadline.weight(.medium)).padding(.horizontal, 20)
      }
    }.padKeys(active: !info && export == nil && problem == nil) {
      var keys = [
        PadKey("關閉快速查看", UIKeyCommand.inputEscape) { dismiss() },
        PadKey("關閉快速查看", " ") { dismiss() },
        PadKey("取得資料", "i", .command) { info = true },
      ]
      if index > 0 { keys.append(PadKey("上一個檔案", UIKeyCommand.inputLeftArrow) { step(-1) }) }
      if index + 1 < choice.items.count {
        keys.append(PadKey("下一個檔案", UIKeyCommand.inputRightArrow) { step(1) })
      }
      return keys
    }.background(Color(uiColor: .systemBackground)).task(id: file.id) {
      work.updateMark(file, field: "opened")
    }
    .sheet(isPresented: $info) { ItemInfo(item: file).environment(work) }
    .sheet(item: $export) { item in
      ShareActivity(items: [item.url]) {
        try? FileManager.default.removeItem(at: item.url.deletingLastPathComponent())
      }
    }
    .alert("無法分享", isPresented: Binding(get: { problem != nil }, set: { if !$0 { problem = nil } }))
    {
      Button("好") {}
    } message: {
      Text(problem ?? "")
    }
  }
  private struct ExportItem: Identifiable {
    let url: URL
    var id: URL { url }
  }
}
private enum PreviewData {
  case loading, folder
  case image(UIImage)
  case pdf(PDFDocument)
  case text(String, Bool)
  case media(AVPlayer)
  case document(URL)
  case unavailable(String)
}
private final class PreviewResources {
  var localFile: URL?
  var player: AVPlayer?
  func release() {
    player?.pause()
    player?.replaceCurrentItem(with: nil)
    player = nil
    if let localFile {
      try? FileManager.default.removeItem(at: localFile.deletingLastPathComponent())
      self.localFile = nil
    }
  }
  deinit { release() }
}
struct PreviewBody: View {
  @Environment(\.finderSurfaceActive) private var active
  let file: FinderItem, inline: Bool
  @Binding var zoomed: Bool
  @Environment(FinderWorkspace.self) private var work
  @State private var value: PreviewData = .loading
  @State private var attempt = 0
  @State private var password = ""
  @State private var wrong = false
  @State private var unlocked = false
  @State private var resources = PreviewResources()
  @State private var loadedAttempt: Int?
  var body: some View {
    Group {
      switch value {
      case .loading: ProgressView("正在載入預覽")
      case .folder: NativeFileIcon(item: file, size: inline ? 180 : 240)
      case .image(let image): ZoomImage(image: image, zoomed: $zoomed)
      case .text(let text, let shortened):
        ScrollView {
          VStack(alignment: .leading, spacing: 10) {
            if shortened { Text("顯示開首 128 KiB").font(.caption).foregroundStyle(.secondary) }
            Text(text.isEmpty ? "空白文件" : text).font(.system(.body, design: .monospaced))
              .textSelection(.enabled)
              .accessibilityIdentifier("previewText").frame(
                maxWidth: .infinity, alignment: .leading)
          }.padding()
        }
      case .pdf(let doc):
        if doc.isLocked && !unlocked {
          VStack {
            Text(wrong ? "密碼不正確，再試一次。" : "這份 PDF 需要密碼。")
            SecureField("PDF 密碼", text: $password).textFieldStyle(.roundedBorder)
            Button("開啟 PDF") {
              unlocked = doc.unlock(withPassword: password)
              wrong = !unlocked
              password = ""
            }
          }.frame(maxWidth: 280)
        } else {
          PDFPages(document: doc, floating: !inline)
        }
      case .media(let p): VideoPlayer(player: p).accessibilityIdentifier("mediaPreview")
      case .document(let url): SystemDocument(url: url)
      case .unavailable(let message):
        VStack(spacing: 12) {
          NativeFileIcon(item: file, size: 90)
          Text(file.name).font(.headline)
          Text(message).font(.subheadline).foregroundStyle(.secondary)
          if message != "此格式暫未有預覽。" { Button("再試一次") { attempt += 1 } }
        }
      }
    }.frame(maxWidth: .infinity, maxHeight: .infinity).task(id: attempt) { await load() }
      .onChange(of: active) { _, active in if !active { resources.player?.pause() } }
      .onDisappear { resources.player?.pause() }
  }
  private func load() async {
    guard work.isCurrent, !Task.isCancelled, loadedAttempt != attempt else { return }
    resources.release()
    defer { if work.isCurrent && !Task.isCancelled { loadedAttempt = attempt } }
    value = .loading
    let type = file.type
    if file.entry.isFolder || file.archiveStem != nil {
      value = .folder
      return
    }
    do {
      if type.conforms(to: .movie) || type.conforms(to: .audio) {
        if inline {
          value = .folder
          return
        }
        let asset = try await work.client.mediaAsset(file)
        try work.checkSession()
        let playable = try await asset.load(.isPlayable)
        try work.checkSession()
        guard playable else { throw URLError(.cannotDecodeContentData) }
        let p = AVPlayer(playerItem: AVPlayerItem(asset: asset))
        resources.player = p
        value = .media(p)
      } else if type.conforms(to: .text)
        || ["md", "json", "log", "csv", "yaml", "yml", "js", "ts", "py", "sh", "toml"].contains(
          (file.name as NSString).pathExtension.lowercased())
      {
        let (text, short) = try await work.client.previewText(file)
        try work.checkSession()
        value = .text(text, short)
      } else {
        let office = [
          "doc", "docx", "xls", "xlsx", "ppt", "pptx", "pages", "numbers", "key", "rtf",
        ].contains((file.name as NSString).pathExtension.lowercased())
        guard
          type.conforms(to: .image) || type.conforms(to: .pdf)
            || (office && work.rights(file.address.source)?.download == true)
        else {
          value = .unavailable("此格式暫未有預覽。")
          return
        }
        let url = try await work.client.temporaryFile(file)
        if Task.isCancelled || !work.isCurrent {
          try? FileManager.default.removeItem(at: url.deletingLastPathComponent())
          return
        }
        resources.localFile = url
        if type.conforms(to: .image) {
          let maxSize = inline ? 1800 : 4096
          let image = await Task.detached(priority: .userInitiated) {
            guard let src = CGImageSourceCreateWithURL(url as CFURL, nil) else {
              return Optional<CGImage>.none
            }
            let opts: [CFString: Any] = [
              kCGImageSourceCreateThumbnailFromImageAlways: true,
              kCGImageSourceCreateThumbnailWithTransform: true,
              kCGImageSourceThumbnailMaxPixelSize: maxSize,
            ]
            return CGImageSourceCreateThumbnailAtIndex(src, 0, opts as CFDictionary)
          }.value
          try work.checkSession()
          guard let image else { throw URLError(.cannotDecodeContentData) }
          value = .image(UIImage(cgImage: image))
        } else if type.conforms(to: .pdf), let pdf = PDFDocument(url: url) {
          value = .pdf(pdf)
        } else if office, QLPreviewController.canPreview(url as NSURL) {
          value = .document(url)
        } else {
          value = .unavailable("此格式暫未有預覽。")
        }
      }
    } catch {
      if work.isCurrent && !Task.isCancelled { value = .unavailable("未能載入預覽。" + error.localizedDescription) }
    }
  }
}
private struct PDFPages: View {
  let document: PDFDocument
  let floating: Bool
  @State private var page = 0
  var body: some View {
    if floating {
      PDFCanvas(document: document, page: $page)
        .overlay(alignment: .bottomTrailing) {
          pageControls.padding(.horizontal, 3).background(.regularMaterial, in: Capsule())
            .overlay(Capsule().strokeBorder(.quaternary)).padding(12)
        }
    } else {
      VStack(spacing: 0) {
        PDFCanvas(document: document, page: $page)
        pageControls
      }
    }
  }
  private var pageControls: some View {
    HStack(spacing: 3) {
      Button {
        page = max(0, page - 1)
      } label: {
        Image(systemName: "chevron.backward").frame(width: 44, height: 44).contentShape(Rectangle())
      }
      .disabled(page == 0).accessibilityLabel("PDF 上一頁")
      Text("第 \(page+1) / \(document.pageCount) 頁").font(.caption.monospacedDigit())
        .accessibilityIdentifier("pdfPage")
      Button {
        page = min(document.pageCount - 1, page + 1)
      } label: {
        Image(systemName: "chevron.forward").frame(width: 44, height: 44).contentShape(Rectangle())
      }
      .disabled(page + 1 >= document.pageCount).accessibilityLabel("PDF 下一頁")
    }
  }
}
private struct PDFCanvas: UIViewRepresentable {
  let document: PDFDocument
  @Binding var page: Int
  final class Coordinator: NSObject {
    var parent: PDFCanvas
    init(_ parent: PDFCanvas) { self.parent = parent }
    @objc func changed(_ n: Notification) {
      guard let v = n.object as? PDFView, let p = v.currentPage else { return }
      let index = parent.document.index(for: p)
      if index != NSNotFound && parent.page != index { parent.page = index }
    }
  }
  func makeCoordinator() -> Coordinator { Coordinator(self) }
  func makeUIView(context: Context) -> PDFView {
    let v = PDFView()
    v.displayMode = .singlePage
    v.displayDirection = .horizontal
    v.autoScales = true
    v.document = document
    NotificationCenter.default.addObserver(
      context.coordinator, selector: #selector(Coordinator.changed(_:)), name: .PDFViewPageChanged,
      object: v)
    return v
  }
  func updateUIView(_ v: PDFView, context: Context) {
    context.coordinator.parent = self
    if let p = document.page(at: page), v.currentPage !== p { v.go(to: p) }
  }
  static func dismantleUIView(_ v: PDFView, coordinator: Coordinator) {
    NotificationCenter.default.removeObserver(coordinator)
  }
}
private struct ZoomImage: UIViewRepresentable {
  let image: UIImage
  @Binding var zoomed: Bool
  final class Coordinator: NSObject, UIScrollViewDelegate {
    var parent: ZoomImage
    let picture = UIImageView()
    init(_ parent: ZoomImage) { self.parent = parent }
    func viewForZooming(in scrollView: UIScrollView) -> UIView? { picture }
    func scrollViewDidZoom(_ scrollView: UIScrollView) {
      let next = scrollView.zoomScale > 1.02
      if parent.zoomed != next { parent.zoomed = next }
    }
    @objc func twice(_ gesture: UITapGestureRecognizer) {
      guard let s = gesture.view as? UIScrollView else { return }
      let p = gesture.location(in: picture)
      if s.zoomScale > 1 {
        s.setZoomScale(1, animated: true)
      } else {
        s.zoom(
          to: CGRect(
            x: p.x - s.bounds.width / 4, y: p.y - s.bounds.height / 4, width: s.bounds.width / 2,
            height: s.bounds.height / 2), animated: true)
      }
    }
  }
  func makeCoordinator() -> Coordinator { Coordinator(self) }
  func makeUIView(context: Context) -> UIScrollView {
    let s = UIScrollView()
    s.delegate = context.coordinator
    s.minimumZoomScale = 1
    s.maximumZoomScale = 5
    s.showsVerticalScrollIndicator = false
    s.showsHorizontalScrollIndicator = false
    let v = context.coordinator.picture
    v.contentMode = .scaleAspectFit
    v.image = image
    v.accessibilityLabel = "影像預覽"
    v.isAccessibilityElement = true
    v.translatesAutoresizingMaskIntoConstraints = false
    s.addSubview(v)
    NSLayoutConstraint.activate([
      v.leadingAnchor.constraint(equalTo: s.contentLayoutGuide.leadingAnchor),
      v.topAnchor.constraint(equalTo: s.contentLayoutGuide.topAnchor),
      v.trailingAnchor.constraint(equalTo: s.contentLayoutGuide.trailingAnchor),
      v.bottomAnchor.constraint(equalTo: s.contentLayoutGuide.bottomAnchor),
      v.widthAnchor.constraint(equalTo: s.frameLayoutGuide.widthAnchor),
      v.heightAnchor.constraint(equalTo: s.frameLayoutGuide.heightAnchor),
    ])
    let tap = UITapGestureRecognizer(
      target: context.coordinator, action: #selector(Coordinator.twice(_:)))
    tap.numberOfTapsRequired = 2
    s.addGestureRecognizer(tap)
    return s
  }
  func updateUIView(_ s: UIScrollView, context: Context) { context.coordinator.parent = self }
}
private struct SystemDocument: UIViewControllerRepresentable {
  let url: URL
  class Coordinator: NSObject, QLPreviewControllerDataSource {
    let url: URL
    init(_ u: URL) { url = u }
    func numberOfPreviewItems(in controller: QLPreviewController) -> Int { 1 }
    func previewController(_ controller: QLPreviewController, previewItemAt index: Int)
      -> QLPreviewItem
    { url as NSURL }
  }
  func makeCoordinator() -> Coordinator { Coordinator(url) }
  func makeUIViewController(context: Context) -> QLPreviewController {
    let c = QLPreviewController()
    c.dataSource = context.coordinator
    return c
  }
  func updateUIViewController(_ c: QLPreviewController, context: Context) {}
}
