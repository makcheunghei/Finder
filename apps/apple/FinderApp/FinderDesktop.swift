import SwiftUI
import UIKit

private struct FinderSurfaceActiveKey: EnvironmentKey {
  static let defaultValue = true
}
extension EnvironmentValues {
  var finderSurfaceActive: Bool {
    get { self[FinderSurfaceActiveKey.self] }
    set { self[FinderSurfaceActiveKey.self] = newValue }
  }
}

/// A window keeps its hosting view while minimised, including UIKit's PDF, zoom and scroll state.
@MainActor @Observable final class FinderDesktopWindow: Identifiable {
  let id = UUID()
  let document: FinderItem?
  let sequence: [FinderItem]
  let initialPlace: NativePlace?
  var place: NativePlace?
  var phoneSection = PhoneTab.browse
  var title: String
  var mode: FinderMode = UIDevice.current.userInterfaceIdiom == .pad ? .icons : .list
  var order: FinderOrder = .name
  var reversed = false
  var previewOffset = CGSize.zero
  func boundedOffset(_ offset: CGSize, in limit: CGSize) -> CGSize {
    CGSize(
      width: min(limit.width, max(-limit.width, offset.width)),
      height: min(limit.height, max(-limit.height, offset.height)))
  }
  var miniature: UIImage?
  @ObservationIgnored weak var surface: UIView?

  init(place: NativePlace?) {
    initialPlace = place
    self.place = place
    title = place?.title ?? "瀏覽"
    document = nil
    sequence = []
  }

  init(document: FinderItem, sequence: [FinderItem]) {
    self.document = document
    self.sequence = sequence
    title = document.name
    initialPlace = nil
  }

  func capture() {
    guard document != nil, let surface, let sceneWindow = surface.window, !surface.bounds.isEmpty,
      sceneWindow.windowScene?.activationState == .foregroundActive,
      sceneWindow.rootViewController?.presentedViewController == nil
    else { return }
    let bounds = surface.bounds
    let scale = min(240 / bounds.width, 160 / bounds.height, 1)
    let size = CGSize(width: bounds.width * scale, height: bounds.height * scale)
    let format = UIGraphicsImageRendererFormat()
    format.scale = 1
    format.opaque = true
    miniature = UIGraphicsImageRenderer(size: size, format: format).image { context in
      context.cgContext.scaleBy(x: scale, y: scale)
      surface.drawHierarchy(in: bounds, afterScreenUpdates: false)
    }
  }
}

@MainActor @Observable final class FinderDesktop {
  var windows: [FinderDesktopWindow]
  var tabID: UUID?
  var previewID: UUID?
  var activeID: UUID? { previewID ?? tabID }
  var lastDockRect: CGRect?
  private let preferencePrefix: String
  init(server: URL?, user: String) {
    preferencePrefix = "finder.layout." + (server?.absoluteString ?? "") + "\n" + user + "."
    let defaults = UserDefaults.standard
    let initial = FinderDesktopWindow(place: nil)
    // Adopt the old single-account device preferences once, for the upgrading account.
    let legacyMode =
      UIDevice.current.userInterfaceIdiom == .pad ? "native.pad.view" : "native.phone.view"
    if defaults.string(forKey: "finder.layout.legacyOwner") == nil {
      for (key, suffix) in [
        (legacyMode, "view"), ("native.sort", "sort"), ("native.reverse", "reverse"),
      ] {
        if let value = defaults.object(forKey: key) {
          defaults.set(value, forKey: preferencePrefix + suffix)
        }
      }
      defaults.set(preferencePrefix, forKey: "finder.layout.legacyOwner")
    }
    if let mode = defaults.string(forKey: preferencePrefix + "view").flatMap(
      FinderMode.init(rawValue:))
    {
      initial.mode = mode
    }
    if let sort = defaults.string(forKey: preferencePrefix + "sort").flatMap(
      FinderOrder.init(rawValue:))
    {
      initial.order = sort
    }
    initial.reversed = defaults.bool(forKey: preferencePrefix + "reverse")
    windows = [initial]
    tabID = initial.id
  }

  func saveLayout(_ window: FinderDesktopWindow) {
    let defaults = UserDefaults.standard
    defaults.set(window.mode.rawValue, forKey: preferencePrefix + "view")
    defaults.set(window.order.rawValue, forKey: preferencePrefix + "sort")
    defaults.set(window.reversed, forKey: preferencePrefix + "reverse")
  }
  private func captureActive() { windows.first { $0.id == activeID }?.capture() }
  func newTab() {
    let current = windows.first { $0.id == tabID }
    let tab = FinderDesktopWindow(place: current?.place)
    if let current {
      tab.mode = current.mode
      tab.order = current.order
      tab.reversed = current.reversed
    }
    captureActive()
    windows.append(tab)
    previewID = nil
    tabID = tab.id
  }
  func open(_ item: FinderItem, in sequence: [FinderItem]) {
    if let existing = windows.first(where: { $0.document?.id == item.id }) {
      focus(existing)
    } else {
      captureActive()
      let preview = FinderDesktopWindow(document: item, sequence: sequence)
      windows.append(preview)
      previewID = preview.id
    }
  }
  func focus(_ window: FinderDesktopWindow) {
    guard activeID != window.id else { return }
    captureActive()
    if window.document == nil {
      previewID = nil
      tabID = window.id
    } else {
      previewID = window.id
    }
  }
  func minimise() {
    guard previewID != nil else { return }
    captureActive()
    previewID = nil
  }
  func close(_ window: FinderDesktopWindow) {
    windows.removeAll { $0.id == window.id }
    if previewID == window.id { previewID = nil }
    if tabID == window.id { tabID = windows.last { $0.document == nil }?.id }
  }
}

struct NativeDesktop: View {
  @Environment(FinderWorkspace.self) private var work
  @Environment(\.scenePhase) private var phase
  private let pad = UIDevice.current.userInterfaceIdiom == .pad

  var body: some View {
    let desktop = work.desktop
    GeometryReader { geometry in
      let root = geometry.frame(in: .global)
      let anchor = desktop.lastDockRect
      let dockBottom = min(geometry.size.height - 8, (anchor?.maxY ?? (root.maxY - 8)) - root.minY)
      let dockCenter = min(geometry.size.width, max(0, (anchor?.midX ?? root.midX) - root.minX))
      let previewHeight = max(80, dockBottom - 58)
      ZStack {
        FinderSurface.canvas.ignoresSafeArea()
        ForEach(desktop.windows.filter { $0.document == nil }) { window in
          tile(window, visible: desktop.tabID == window.id) {
            VStack(spacing: 0) {
              let tabs = desktop.windows.filter { $0.document == nil }
              if tabs.count > 1 { FinderTabStrip(tabs: tabs, desktop: desktop) }
              if pad { PadFinder(window: window) } else { PhoneFinder(window: window) }
            }
          }
          .accessibilityHidden(desktop.activeID != window.id)
          .allowsHitTesting(desktop.activeID == window.id)
        }
        if desktop.previewID != nil {
          Button(action: desktop.minimise) { Rectangle().fill(.black.opacity(0.16)) }
            .buttonStyle(.plain).accessibilityLabel("縮小預覽視窗")
            .accessibilityIdentifier("previewBackdrop")
        }
        ForEach(desktop.windows.filter { $0.document != nil }) { window in
          if let document = window.document {
            let visible = desktop.previewID == window.id
            let size = CGSize(width: min(840, geometry.size.width * 0.88),
                              height: min(800, previewHeight * 0.86))
            let limit = pad ? CGSize(width: (geometry.size.width - size.width) / 2,
                                     height: (previewHeight - size.height) / 2) : .zero
            tile(window, visible: visible) {
              DocumentWindow(window: window, file: document, movementLimit: limit)
            }
            .frame(maxWidth: pad ? size.width : .infinity, maxHeight: pad ? size.height : .infinity)
            .clipShape(RoundedRectangle(cornerRadius: 16))
            .offset(window.boundedOffset(window.previewOffset, in: limit))
            .shadow(color: .black.opacity(visible ? 0.2 : 0), radius: 12, y: 4)
            .padding(.horizontal, pad ? 0 : 12).padding(.vertical, pad ? 0 : 20)
            .frame(height: previewHeight).frame(maxHeight: .infinity, alignment: .top)
            .accessibilityHidden(!visible).allowsHitTesting(visible)
          }
        }
        if desktop.previewID != nil || desktop.tabID == nil {
          DesktopDock(
            desktop: desktop,
            availableWidth: min(
              geometry.size.width, 2 * min(dockCenter, geometry.size.width - dockCenter))
          )
          .position(x: dockCenter, y: dockBottom - 25)
        }
      }
    }.background {
      if pad { PadDropScene(work: work).allowsHitTesting(false).accessibilityHidden(true) }
    }
    .onChange(of: desktop.activeID) {
      work.itemDrops.clearPointerHover()
      work.itemDrops.clearHover()
    }
    .onChange(of: work.browserKeysAvailable) { _, allowed in if !allowed { work.itemDrops.reset() }
    }
    .onChange(of: phase) { _, phase in if phase != .active { work.itemDrops.reset() } }
  }

  private func tile<Content: View>(
    _ window: FinderDesktopWindow, visible: Bool,
    @ViewBuilder content: () -> Content
  ) -> some View {
    RetainedSurface(
      window: window, visible: visible, interactive: work.desktop.activeID == window.id,
      content: content().environment(work.client).environment(work).environment(window)
        .environment(\.finderSurfaceActive, work.desktop.activeID == window.id)
    )
    .opacity(visible ? 1 : 0)
    .accessibilityElement(children: work.desktop.activeID == window.id ? .contain : .ignore)
    .accessibilityHidden(work.desktop.activeID != window.id)
    .task(id: work.desktop.activeID == window.id) {
      guard window.document != nil, work.desktop.activeID == window.id else { return }
      // Capture the live view after layout; switching/minimising also captures synchronously.
      try? await Task.sleep(for: .milliseconds(400))
      while !Task.isCancelled && work.isCurrent {
        if work.sheet == nil && work.preview == nil && !work.copies.expanded { window.capture() }
        do { try await Task.sleep(for: .seconds(3)) } catch { return }
      }
    }
  }
}

// UIAccessibility can enumerate children of transparent SwiftUI and PDFKit windows.
// Detach the hidden view from the scene while retaining its controller and SwiftUI storage.
private struct RetainedSurface<Content: View>: UIViewControllerRepresentable {
  let window: FinderDesktopWindow
  let visible: Bool
  let interactive: Bool
  let content: Content

  final class Container: UIViewController {
    let host: UIHostingController<Content>
    init(content: Content) {
      host = UIHostingController(rootView: content)
      host.overrideUserInterfaceStyle = .dark
      host.safeAreaRegions = []
      super.init(nibName: nil, bundle: nil)
    }
    required init?(coder: NSCoder) { nil }
    func display(visible: Bool, interactive: Bool) {
      if visible && host.parent == nil {
        addChild(host)
        host.view.frame = view.bounds
        host.view.autoresizingMask = [.flexibleWidth, .flexibleHeight]
        view.addSubview(host.view)
        host.didMove(toParent: self)
      } else if !visible && host.parent != nil {
        host.willMove(toParent: nil)
        host.view.removeFromSuperview()
        host.removeFromParent()
      }
      view.accessibilityElementsHidden = !interactive
      view.isUserInteractionEnabled = interactive
    }
  }
  func makeUIViewController(context: Context) -> Container {
    let container = Container(content: content)
    window.surface = container.host.view
    return container
  }
  func updateUIViewController(_ controller: Container, context: Context) {
    controller.host.rootView = content
    controller.display(visible: visible, interactive: interactive)
  }
}

private struct FinderTabStrip: View {
  @Environment(FinderWorkspace.self) private var work
  let tabs: [FinderDesktopWindow]
  let desktop: FinderDesktop
  var body: some View {
    ScrollViewReader { proxy in
      ScrollView(.horizontal) {
        HStack(spacing: 3) {
          ForEach(tabs) { tab in
            let selected = desktop.tabID == tab.id
            HStack(spacing: 0) {
              Button {
                desktop.focus(tab)
              } label: {
                Label(tab.title, systemImage: "folder").lineLimit(1)
                  .padding(.horizontal, 10).frame(minHeight: 44).contentShape(Rectangle())
              }.accessibilityAddTraits(selected ? .isSelected : [])
                .accessibilityIdentifier("finderTab-" + tab.title)
              if selected {
                Button {
                  desktop.close(tab)
                } label: {
                  Image(systemName: "xmark").font(.caption).frame(width: 44, height: 44)
                    .contentShape(Rectangle())
                }.accessibilityLabel("關閉分頁").accessibilityIdentifier("closeFinderTab")
              }
            }.background(
              selected ? Color.accentColor.opacity(0.13) : .clear,
              in: RoundedRectangle(cornerRadius: 8)
            )
            .finderFolderDrop(
              tab.place?.folder, work: work, priority: 50, focusOnly: true,
              enter: { desktop.focus(tab) }
            )
            .id(tab.id)
          }
        }.padding(.horizontal, 6)
      }.scrollIndicators(.hidden)
        .onChange(of: desktop.tabID, initial: true) { _, id in if let id { proxy.scrollTo(id) } }
    }.buttonStyle(.plain).font(.subheadline).background(.bar)
    Divider()
  }
}

/// Attach the Dock to the Finder pane itself, before its status bar or above its phone tab bar.
extension View {
  func finderDockPane(verticalScroll: Bool = true) -> some View {
    modifier(FinderDockPane(verticalScroll: verticalScroll))
  }
}
private struct FinderDockPane: ViewModifier {
  let verticalScroll: Bool
  @State private var width: CGFloat = 0
  @Environment(FinderWorkspace.self) private var work
  @Environment(FinderDesktopWindow.self) private var window
  func body(content: Content) -> some View {
    content.frame(maxWidth: .infinity, maxHeight: .infinity).contentMargins(.bottom, verticalScroll ? 66 : nil, for: .scrollContent)
      .onGeometryChange(for: CGFloat.self) {
        $0.size.width
      } action: {
        width = $0
      }
      .overlay(alignment: .bottom) {
        if work.desktop.activeID == window.id, width > 0 {
          DesktopDock(desktop: work.desktop, availableWidth: width)
            .background(DockBounds(desktop: work.desktop))
            .padding(.bottom, 8)
        }
      }
  }
}
private struct DockBounds: UIViewRepresentable {
  let desktop: FinderDesktop
  final class Marker: UIView {
    weak var desktop: FinderDesktop?
    override func layoutSubviews() { super.layoutSubviews(); measure() }
    func measure() {
      DispatchQueue.main.async { [weak self] in
        guard let self, let window, let desktop, !bounds.isEmpty else { return }
        let rect = convert(bounds, to: window)
        if rect != desktop.lastDockRect { desktop.lastDockRect = rect }
      }
    }
  }
  func makeUIView(context: Context) -> Marker {
    let view = Marker()
    view.isUserInteractionEnabled = false
    view.desktop = desktop
    return view
  }
  func updateUIView(_ view: Marker, context: Context) { view.measure() }
}
private extension View {
  @ViewBuilder func finderDockGlass() -> some View {
    if #available(iOS 26.0, *) {
      glassEffect(.regular, in: Capsule())
    } else {
      background(.ultraThinMaterial, in: Capsule())
    }
  }
}

private struct DesktopDock: View {
  let desktop: FinderDesktop, availableWidth: CGFloat
  @Environment(FinderWorkspace.self) private var work
  @Environment(\.displayScale) private var displayScale
  var body: some View {
    let inset: CGFloat = 3
    let spacing: CGFloat = 4
    let dividerWidth = 1 / displayScale
    let controls = 2 * inset + dividerWidth + 44 + 2 * spacing
    let tileWidth = CGFloat(desktop.windows.count) * (64 + spacing) - spacing
    HStack(spacing: spacing) {
      ScrollViewReader { proxy in
        ScrollView(.horizontal) {
          HStack(spacing: spacing) {
            ForEach(desktop.windows) { window in
              DockTile(window: window, desktop: desktop).id(window.id)
            }
          }
        }.scrollIndicators(.hidden)
          .onChange(of: desktop.activeID) { _, id in if let id { proxy.scrollTo(id) } }
      }.frame(width: max(0, min(tileWidth, min(620, availableWidth - 16) - controls)), height: 44)
      Divider().frame(width: dividerWidth, height: 28)
      Button(action: desktop.newTab) {
        Image(systemName: "plus").frame(width: 44, height: 44).contentShape(Rectangle())
          .finderPointerHighlight(shape: Capsule(), enabled: UIDevice.current.userInterfaceIdiom == .pad)
      }.keyboardShortcut("t", modifiers: .command)
        .accessibilityLabel("新增分頁").accessibilityIdentifier("newFinderTab")
    }
    .buttonStyle(.plain).padding(inset)
    .fixedSize().finderDockGlass().contentShape(Capsule())
    .finderFolderDrop(nil, work: work, priority: 40)
    .accessibilityElement(children: .contain).accessibilityIdentifier("finderDock")
    .disabled(
      !work.isCurrent || work.sheet != nil || work.preview != nil || work.pickingFiles
        || work.issue != nil || work.transferSheetPresented)
  }
}

private struct DockTile: View {
  @Environment(FinderWorkspace.self) private var work
  let window: FinderDesktopWindow, desktop: FinderDesktop
  var body: some View {
    let active = desktop.activeID == window.id
    Button {
      desktop.focus(window)
    } label: {
      VStack(spacing: 2) {
        Group {
          if window.document == nil {
            Image("File-finder-folder").resizable().scaledToFit()
          } else if let image = window.miniature {
            Image(uiImage: image).resizable().scaledToFit()
          } else {
            ProgressView().controlSize(.mini)
          }
        }.frame(width: window.document == nil ? 32 : 48, height: 26).clipShape(
          RoundedRectangle(cornerRadius: 4))
        Text(window.title).font(.system(size: 10)).lineLimit(1).truncationMode(.middle)
      }.padding(.horizontal, 3).frame(width: 64, height: 44).contentShape(Rectangle())
        .background(active ? Color.accentColor.opacity(0.16) : .clear, in: Capsule())
        .finderPointerHighlight(shape: Capsule(), enabled: !active && UIDevice.current.userInterfaceIdiom == .pad)
    }
    .finderFolderDrop(
      window.document == nil ? window.place?.folder : nil, work: work, priority: 50,
      focusOnly: window.document == nil,
      enter: { desktop.focus(window) }
    )
    .accessibilityLabel((window.document == nil ? "分頁，" : "預覽，") + window.title)
    .accessibilityIdentifier((window.document == nil ? "dockTab-" : "dockPreview-") + window.title)
    .accessibilityAddTraits(active ? .isSelected : [])
    .accessibilityActions {
      if active && window.document != nil { Button("縮小") { desktop.minimise() } }
      Button("關閉") { desktop.close(window) }
    }
    .contextMenu {
      if active && window.document != nil { Button("縮小", systemImage: "minus") { desktop.minimise() } }
      Button("關閉", systemImage: "xmark") { desktop.close(window) }
    }
  }
}
