import SwiftUI
import UIKit

private struct MarqueeAnchors: PreferenceKey {
  struct Layout {
    var cells: [FolderAddress: Anchor<CGRect>] = [:]
    var areas: [Anchor<CGRect>] = []
  }
  static var defaultValue: Layout { Layout() }
  static func reduce(value: inout Layout, nextValue: () -> Layout) {
    let next = nextValue()
    value.cells.merge(next.cells) { _, last in last }
    value.areas += next.areas
  }
}

extension View {
  func finderCellBounds(_ address: FolderAddress) -> some View {
    anchorPreference(key: MarqueeAnchors.self, value: .bounds) { .init(cells: [address: $0]) }
  }
  func finderMarqueeArea(_ enabled: Bool = true) -> some View {
    transformAnchorPreference(key: MarqueeAnchors.self, value: .bounds) { layout, anchor in
      if enabled { layout.areas.append(anchor) }
    }
  }
}

struct PadMarquee: ViewModifier {
  var enabled: Bool
  @Binding var selection: Set<FolderAddress>
  var finished: (Set<FolderAddress>) -> Void
  @State private var rect: CGRect?
  @State private var initial = Set<FolderAddress>()

  func body(content: Content) -> some View {
    content.overlayPreferenceValue(MarqueeAnchors.self) { anchors in
      if enabled {
        GeometryReader { proxy in
          let cells = anchors.cells.mapValues { proxy[$0] }
          let areas = anchors.areas.map {
            proxy[$0].intersection(CGRect(origin: .zero, size: proxy.size))
          }
          ZStack(alignment: .topLeading) {
            PointerDragSurface(
              start: { point in
                return areas.first { $0.contains(point) } != nil
                  && !cells.values.contains { $0.contains(point) }
              },
              drag: { phase, origin, point, modifiers in
                if phase == .began { initial = selection }
                if phase == .cancelled {
                  selection = initial
                  rect = nil
                  return
                }
                guard let area = areas.first(where: { $0.contains(origin) }) else {
                  rect = nil
                  return
                }
                let box = CGRect(
                  x: min(origin.x, point.x), y: min(origin.y, point.y),
                  width: abs(point.x - origin.x), height: abs(point.y - origin.y)
                ).intersection(area)
                let hits = Set(cells.compactMap { box.intersects($0.value) ? $0.key : nil })
                selection =
                  modifiers.contains(.command)
                  ? initial.symmetricDifference(hits)
                  : modifiers.contains(.shift) ? initial.union(hits) : hits
                rect = phase == .ended ? nil : box
                if phase == .ended { finished(selection) }
              })
            if let rect, !rect.isNull {
              Rectangle().fill(Color.accentColor.opacity(0.16))
                .overlay(Rectangle().strokeBorder(Color.accentColor, lineWidth: 1))
                .frame(width: rect.width, height: rect.height).offset(x: rect.minX, y: rect.minY)
                .allowsHitTesting(false).accessibilityHidden(true)
            }
          }
        }
        .allowsHitTesting(false)
      }
    }
    .onChange(of: enabled) { _, active in if !active { rect = nil } }
  }
}

private struct PointerDragSurface: UIViewRepresentable {
  var start: (CGPoint) -> Bool
  var drag: (UIGestureRecognizer.State, CGPoint, CGPoint, UIKeyModifierFlags) -> Void
  func makeUIView(context: Context) -> Surface { Surface() }
  func updateUIView(_ view: Surface, context: Context) { view.config = self }
  static func dismantleUIView(_ view: Surface, coordinator: ()) { view.detach() }

  final class Surface: UIView, UIGestureRecognizerDelegate {
    var config: PointerDragSurface?
    private var origin = CGPoint.zero
    private lazy var pan: UIPanGestureRecognizer = {
      let pan = UIPanGestureRecognizer(target: self, action: #selector(moved(_:)))
      pan.allowedTouchTypes = [NSNumber(value: UITouch.TouchType.indirectPointer.rawValue)]
      pan.allowedScrollTypesMask = []
      pan.maximumNumberOfTouches = 1
      pan.delegate = self
      return pan
    }()
    override func didMoveToWindow() {
      super.didMoveToWindow()
      detach()
      window?.addGestureRecognizer(pan)
    }
    func detach() { pan.view?.removeGestureRecognizer(pan) }
    func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer, shouldReceive event: UIEvent)
      -> Bool
    {
      return event.type == .touches && event.buttonMask == .primary
    }
    func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer, shouldReceive touch: UITouch)
      -> Bool
    {
      guard touch.type == .indirectPointer else { return false }
      origin = touch.location(in: self)
      return bounds.contains(origin) && config?.start(origin) == true
    }
    func gestureRecognizer(
      _ gestureRecognizer: UIGestureRecognizer, shouldBeRequiredToFailBy other: UIGestureRecognizer
    ) -> Bool {
      other.view is UIScrollView && other is UIPanGestureRecognizer
    }
    @objc private func moved(_ sender: UIPanGestureRecognizer) {
      config?.drag(sender.state, origin, sender.location(in: self), sender.modifierFlags)
    }
  }
}


// The drag may outlive its source cell, a spring-opened folder, or even a tab's hosting view.
// Keep one local UIKit drop interaction on the scene window and resolve the live destination at release.
@MainActor final class PadItemDrops: NSObject, UIDropInteractionDelegate, UIGestureRecognizerDelegate {
  struct Payload {
    let sessionID: UUID
    let type = Credentials.namespace.lowercased() + ".drag." + UUID().uuidString.lowercased()
    let items: [FinderItem]
  }
  weak var work: FinderWorkspace?
  let regions = NSHashTable<PadDropRegion>.weakObjects()
  private var payload: Payload?
  private var dragSessionID: ObjectIdentifier?
  private weak var hovering: PadDropRegion?
  private var spring: Task<Void, Never>?
  private lazy var interaction = UIDropInteraction(delegate: self)
  fileprivate let folderGrips = NSHashTable<ColumnFolderGrip.Handle>.weakObjects()
  private weak var localSource: PadDropRegion?
  private weak var pressedGrip: ColumnFolderGrip.Handle?
  private var pressOrigin = CGPoint.zero
  private var localItems: [FinderItem] = []
  private var localPoint = CGPoint.zero
  private var localSession: UUID?
  private let badge = UILabel()
  private lazy var primaryPan: UIPanGestureRecognizer = {
    let pan = UIPanGestureRecognizer(target: self, action: #selector(dragMoved(_:)))
    pan.allowedTouchTypes = [NSNumber(value: UITouch.TouchType.indirectPointer.rawValue)]
    pan.allowedScrollTypesMask = []
    pan.maximumNumberOfTouches = 1
    pan.delegate = self
    return pan
  }()

  private lazy var folderPress: UILongPressGestureRecognizer = {
    let press = UILongPressGestureRecognizer(target: self, action: #selector(dragMoved(_:)))
    press.allowedTouchTypes = [NSNumber(value: UITouch.TouchType.direct.rawValue)]
    press.minimumPressDuration = 0.4
    press.allowableMovement = 7
    press.delegate = self
    return press
  }()

  func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer, shouldReceive event: UIEvent) -> Bool {
    event.type == .touches && (gestureRecognizer === folderPress || event.buttonMask == .primary)
  }
  func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer, shouldReceive touch: UITouch) -> Bool {
    guard localSession == nil, let window = gestureRecognizer.view, let work, work.browserKeysAvailable,
      work.desktop.previewID == nil else { return false }
    let point = touch.location(in: window)
    guard let source = region(at: point, sourcesOnly: true) else { return false }
    if gestureRecognizer === folderPress {
      guard touch.type == .direct, let folder = source.folder,
        let grip = folderGrips.allObjects.first(where: {
          $0.window === window && $0.folder == folder && $0.bounds.contains($0.convert(point, from: window))
        }) else { return false }
      guard touch.view?.isDescendant(of: grip) == true else { return false }
      pressOrigin = point
      pressedGrip = grip
    } else if touch.type != .indirectPointer { return false }
    localSource = source
    return true
  }
  func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer,
    shouldBeRequiredToFailBy other: UIGestureRecognizer) -> Bool {
    // Prioritize only the two inputs accepted above: a primary item drag and a
    // held column grip. Secondary clicks, other finger input and marquee pass through.
    other.view?.window === interaction.view
  }

  @objc private func dragMoved(_ pan: UIGestureRecognizer) {
    guard let window = pan.view, let work, work.isCurrent else { return }
    let point = pan.location(in: window)
    var phase = pan.state
    // Keep the hold pending until the finger moves, or present the actions on a stationary release.
    if pan === folderPress && localSession == nil {
      guard let grip = pressedGrip, grip.window === window, let source = localSource,
        source.folder == grip.folder, work.browserKeysAvailable else { return }
      let distance = hypot(point.x - pressOrigin.x, point.y - pressOrigin.y)
      switch phase {
      case .changed where distance > folderPress.allowableMovement:
        pressedGrip = nil
        phase = .began
      case .ended where distance <= folderPress.allowableMovement:
        pressedGrip = nil
        guard source.containsScenePoint(point) else { return }
        grip.presentMenu(at: grip.convert(point, from: window))
        return
      default: return
      }
    }
    switch phase {
    case .began:
      guard work.browserKeysAvailable, work.desktop.previewID == nil,
        let picked = localSource?.dragItems?(), !picked.isEmpty else { return }
      reset()
      localItems = picked
      localSession = work.sessionID
      badge.text = picked.count == 1 ? picked[0].name : "已選取 \(picked.count) 個項目"
      badge.font = .preferredFont(forTextStyle: .caption1)
      badge.textAlignment = .center
      badge.lineBreakMode = .byTruncatingMiddle
      badge.backgroundColor = .secondarySystemBackground
      badge.textColor = .label
      badge.layer.cornerRadius = 6
      badge.clipsToBounds = true
      badge.isUserInteractionEnabled = false
      badge.accessibilityElementsHidden = true
      badge.sizeToFit()
      badge.bounds.size = CGSize(
        width: min(190, badge.bounds.width + 16), height: max(28, badge.bounds.height + 6))
      window.addSubview(badge)
      fallthrough
    case .changed:
      guard localSession == work.sessionID, work.browserKeysAvailable, work.desktop.previewID == nil
      else { reset(); return }
      localPoint = point
      badge.frame.origin = CGPoint(x: min(point.x + 10, window.bounds.width - badge.bounds.width),
                                   y: max(0, point.y - badge.bounds.height - 6))
      _ = updateHover(items: localItems, at: point, work: work) { [weak self] in
        guard let self, self.localSession == work.sessionID, work.browserKeysAvailable else { return nil }
        return self.localPoint
      }
    case .ended:
      guard let sessionID = localSession else { return }
      let items = localItems
      let folder = region(at: point)?.folder
      reset()
      submit(items, sessionID: sessionID, to: folder, work: work)
    case .cancelled, .failed:
      if localSession != nil { reset() }
    default: break
    }
  }
  func attach(to window: UIWindow?, work: FinderWorkspace) {
    self.work = work
    if interaction.view === window { return }
    folderPress.view?.removeGestureRecognizer(folderPress)
    primaryPan.view?.removeGestureRecognizer(primaryPan)
    interaction.view?.removeInteraction(interaction)
    reset()
    window?.addInteraction(interaction)
    window?.addGestureRecognizer(primaryPan)
    window?.addGestureRecognizer(folderPress)
  }
  func begin(_ items: [FinderItem], work: FinderWorkspace) -> NSItemProvider {
    let provider = NSItemProvider()
    guard localSession == nil else { return provider }
    reset()
    guard work.browserKeysAvailable, !items.isEmpty else { return provider }
    let origin = Payload(sessionID: work.sessionID, items: items)
    payload = origin
    provider.registerDataRepresentation(forTypeIdentifier: origin.type, visibility: .ownProcess) {
      done in
      done(Data(), nil)
      return nil
    }
    return provider
  }
  private func origin(_ session: UIDropSession) -> Payload? {
    guard let work, work.browserKeysAvailable, let payload, work.sessionID == payload.sessionID,
      let local = session.localDragSession,
      dragSessionID == nil || dragSessionID == ObjectIdentifier(local),
      session.items.contains(where: {
        $0.itemProvider.registeredTypeIdentifiers.contains(payload.type)
      })
    else { return nil }
    dragSessionID = ObjectIdentifier(local)
    return payload
  }
  private func region(at point: CGPoint, sourcesOnly: Bool = false) -> PadDropRegion? {
    var best: PadDropRegion?
    for view in regions.allObjects where view.window === interaction.view && view.containsScenePoint(point) {
      if sourcesOnly && view.dragItems == nil { continue }
      if !sourcesOnly && view.dragItems != nil && view.folder == nil { continue }
      if best == nil || view.priority > best!.priority { best = view }
    }
    return best
  }
  func clearHover() {
    spring?.cancel()
    spring = nil
    hovering?.highlight(false)
    hovering = nil
  }
  func reset() {
    pressedGrip = nil
    clearHover()
    payload = nil
    dragSessionID = nil
    localSession = nil
    localItems = []
    badge.removeFromSuperview()
  }

  func dropInteraction(_ interaction: UIDropInteraction, canHandle session: UIDropSession) -> Bool {
    origin(session) != nil
  }
  func dropInteraction(_ interaction: UIDropInteraction, sessionDidUpdate session: UIDropSession)
    -> UIDropProposal
  {
    guard let origin = origin(session), let work, let window = interaction.view else {
      return UIDropProposal(operation: .cancel)
    }
    let operation = updateHover(items: origin.items, at: session.location(in: window), work: work) {
      [weak self, weak session, weak window] in
      guard let self, let session, let window, self.origin(session)?.type == origin.type else { return nil }
      return session.location(in: window)
    }
    return UIDropProposal(operation: operation)
  }
  private func updateHover(items: [FinderItem], at point: CGPoint, work: FinderWorkspace,
    currentPoint: @escaping () -> CGPoint?) -> UIDropOperation {
    guard let target = region(at: point) else { clearHover(); return .cancel }
    let operation = target.folder.map { work.dropOperation(items, into: $0) } ?? .forbidden
    if hovering !== target {
      clearHover()
      hovering = target
      target.highlight(operation != .forbidden)
      let viewable = target.folder.map { folder in
        work.rights(folder.source)?.view == true && !items.contains { $0.address == folder }
      }
      if let enter = target.enter, viewable ?? target.focusOnly {
        let folder = target.folder
        spring = Task { @MainActor [weak self, weak target] in
          do { try await Task.sleep(for: .milliseconds(600)) } catch { return }
          guard let self, let target, self.hovering === target, target.folder == folder,
            let point = currentPoint(), self.region(at: point) === target else { return }
          enter()
        }
      }
    }
    return operation
  }
  func dropInteraction(_ interaction: UIDropInteraction, sessionDidExit session: UIDropSession) {
    if let local = session.localDragSession, dragSessionID == ObjectIdentifier(local) {
      clearHover()
    }
  }
  func dropInteraction(_ interaction: UIDropInteraction, sessionDidEnd session: UIDropSession) {
    if let payload,
      session.items.contains(where: {
        $0.itemProvider.registeredTypeIdentifiers.contains(payload.type)
      })
    {
      reset()
    }
  }
  func dropInteraction(_ interaction: UIDropInteraction, performDrop session: UIDropSession) {
    guard let origin = origin(session), let work else { return }
    let folder = interaction.view.flatMap { region(at: session.location(in: $0))?.folder }
    reset()
    submit(origin.items, sessionID: origin.sessionID, to: folder, work: work)
  }
  private func submit(_ items: [FinderItem], sessionID: UUID, to folder: FolderAddress?, work: FinderWorkspace) {
    guard let folder, work.isCurrent, work.sessionID == sessionID, work.desktop.previewID == nil
    else { return }
    let operation = work.dropOperation(items, into: folder)
    guard operation == .move || operation == .copy else { return }
    work.run {
      try work.checkSession()
      guard work.sessionID == sessionID else { throw CancellationError() }
      try await work.transfer(items, to: folder, copy: operation == .copy)
    }
  }
}

struct PadDropScene: UIViewRepresentable {
  let work: FinderWorkspace
  final class Marker: UIView {
    weak var work: FinderWorkspace?
    override func didMoveToWindow() {
      super.didMoveToWindow()
      if let work { work.itemDrops.attach(to: window, work: work) }
    }
  }
  func makeUIView(context: Context) -> Marker {
    let marker = Marker(); marker.work = work; marker.isUserInteractionEnabled = false
    return marker
  }
  func updateUIView(_ marker: Marker, context: Context) {}
}

final class PadDropRegion: UIView {
  var folder: FolderAddress?
  var dragItems: (() -> [FinderItem])?
  var priority = 0
  var focusOnly = false
  var enter: (() -> Void)?
  var highlight: (Bool) -> Void = { _ in }
  func containsScenePoint(_ point: CGPoint) -> Bool {
    guard let window, bounds.contains(convert(point, from: window)) else { return false }
    var ancestor = superview
    while let view = ancestor {
      if view.isHidden || view.alpha < 0.01 { return false }
      if view.clipsToBounds && !view.bounds.contains(view.convert(point, from: window)) {
        return false
      }
      ancestor = view.superview
    }
    return true
  }
}
// Direct touches use the whole folder row. Pointer events continue to the SwiftUI cell.
private struct ColumnFolderGrip: UIViewRepresentable {
  let folder: FolderAddress
  let work: FinderWorkspace
  let tap: () -> Void
  let menu: (@escaping () -> Bool) -> UIMenu

  final class Handle: UIView, UIEditMenuInteractionDelegate {
    var menu: (() -> UIMenu?)?
    private let menuAnchor = UIButton(type: .system)
    private lazy var editMenu = UIEditMenuInteraction(delegate: self)
    func editMenuInteraction(_ interaction: UIEditMenuInteraction,
      menuFor configuration: UIEditMenuConfiguration, suggestedActions: [UIMenuElement]) -> UIMenu? { menu?() }
    func presentMenu(at point: CGPoint) {
      guard window != nil, let actions = menu?() else { return }
      guard #available(iOS 17.4, *) else {
        if editMenu.view == nil { addInteraction(editMenu) }
        editMenu.presentEditMenu(with: UIEditMenuConfiguration(identifier: nil, sourcePoint: point))
        return
      }
      if menuAnchor.superview == nil {
        menuAnchor.showsMenuAsPrimaryAction = true
        menuAnchor.preferredMenuElementOrder = .fixed
        menuAnchor.accessibilityElementsHidden = true
        addSubview(menuAnchor)
      }
      menuAnchor.frame = CGRect(origin: point, size: CGSize(width: 1, height: 1))
      menuAnchor.menu = actions
      menuAnchor.performPrimaryAction()
    }
    var folder: FolderAddress?
    var tap: (() -> Void)?
    override func point(inside point: CGPoint, with event: UIEvent?) -> Bool {
      guard let event, event.type == .touches, event.buttonMask.isEmpty,
        !((event.allTouches ?? []).contains { $0.type == .indirectPointer }) else { return false }
      return bounds.contains(point)
    }
    @objc func tapped() { tap?() }
  }
  func makeUIView(context: Context) -> Handle {
    let grip = Handle()
    let tap = UITapGestureRecognizer(target: grip, action: #selector(Handle.tapped))
    tap.allowedTouchTypes = [NSNumber(value: UITouch.TouchType.direct.rawValue)]
    grip.addGestureRecognizer(tap)
    grip.accessibilityElementsHidden = true
    work.itemDrops.folderGrips.add(grip)
    return grip
  }
  func updateUIView(_ grip: Handle, context: Context) {
    grip.folder = folder
    grip.tap = tap
    grip.menu = { [weak grip, weak work, menu, folder] in
      let available = { [weak grip, weak work] in
        guard let grip, grip.window != nil, grip.folder == folder else { return false }
        return work?.browserKeysAvailable == true
      }
      return available() ? menu(available) : nil
    }
  }
}
extension View {
  @ViewBuilder func columnFolderTouchGrip(_ item: FinderItem, work: FinderWorkspace,
    tap: @escaping () -> Void, menu: @escaping (@escaping () -> Bool) -> UIMenu) -> some View {
    if item.entry.isFolder {
      overlay {
        ColumnFolderGrip(folder: item.address, work: work, tap: tap, menu: menu)
          .accessibilityHidden(true)
      }
    } else { self }
  }
}

private struct DropBounds: UIViewRepresentable {
  let work: FinderWorkspace, folder: FolderAddress?, priority: Int, focusOnly: Bool
  let dragItems: (() -> [FinderItem])?
  let enter: (() -> Void)?, highlight: (Bool) -> Void
  func makeUIView(context: Context) -> PadDropRegion {
    let view = PadDropRegion()
    view.isUserInteractionEnabled = false
    work.itemDrops.regions.add(view)
    return view
  }
  func updateUIView(_ view: PadDropRegion, context: Context) {
    view.dragItems = dragItems
    view.folder = folder; view.priority = priority; view.focusOnly = focusOnly
    view.enter = enter; view.highlight = highlight
  }
}

extension View {
  @ViewBuilder func finderItemDrag(
    _ item: FinderItem, selected: Set<FolderAddress>,
    sequence: @autoclosure @escaping () -> [FinderItem], work: FinderWorkspace,
    enter: @escaping () -> Void
  ) -> some View {
    if UIDevice.current.userInterfaceIdiom == .pad {
      let dragItems = {
        selected.contains(item.id) ? sequence().filter { selected.contains($0.id) } : [item]
      }
      onDrag {
        work.itemDrops.begin(dragItems(), work: work)
      } preview: {
        VStack {
          Image("File-" + item.iconName).resizable().scaledToFit().frame(width: 48, height: 48)
          Text(item.name).font(.caption).lineLimit(1)
        }.padding(6)
      }.finderFolderDrop(
        item.entry.isFolder ? item.address : nil, work: work, priority: 30, dragItems: dragItems,
        enter: item.entry.isFolder ? enter : nil)
    } else {
      self
    }
  }
  @ViewBuilder func finderFolderDrop(
    _ folder: FolderAddress?, work: FinderWorkspace,
    priority: Int = 20, focusOnly: Bool = false, dragItems: (() -> [FinderItem])? = nil,
    enter: (() -> Void)? = nil
  ) -> some View {
    if UIDevice.current.userInterfaceIdiom == .pad {
      modifier(
        FinderFolderDrop(
          folder: folder, work: work, priority: priority, focusOnly: focusOnly, dragItems: dragItems, enter: enter))
    } else {
      self
    }
  }
}
private struct FinderFolderDrop: ViewModifier {
  let folder: FolderAddress?, work: FinderWorkspace, priority: Int, focusOnly: Bool
  let dragItems: (() -> [FinderItem])?
  let enter: (() -> Void)?
  @State private var targeted = false
  func body(content: Content) -> some View {
    content.background {
      DropBounds(
        work: work, folder: folder, priority: priority, focusOnly: focusOnly, dragItems: dragItems, enter: enter,
        highlight: { targeted = $0 }
      ).allowsHitTesting(false).accessibilityHidden(true)
    }.overlay {
      if targeted {
        RoundedRectangle(cornerRadius: 7).strokeBorder(Color.accentColor, lineWidth: 2)
          .allowsHitTesting(false).accessibilityHidden(true)
      }
    }
  }
}
