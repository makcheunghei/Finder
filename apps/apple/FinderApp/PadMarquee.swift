import OSLog
import SwiftUI
import UIKit

private struct MarqueeAnchors: PreferenceKey {
  struct Layout {
    var cells: [FolderAddress: Anchor<CGRect>] = [:]
    var areas: [Anchor<CGRect>] = []
    var exclusions: [Anchor<CGRect>] = []
  }
  static var defaultValue: Layout { Layout() }
  static func reduce(value: inout Layout, nextValue: () -> Layout) {
    let next = nextValue()
    value.cells.merge(next.cells) { _, last in last }
    value.areas += next.areas
    value.exclusions += next.exclusions
  }
}

extension View {
  func finderPointerHighlight<S: Shape>(shape: S, enabled: Bool = true) -> some View {
    modifier(FinderPointerHighlight(shape: shape, enabled: enabled))
  }
  func finderPointerHighlight(enabled: Bool = true) -> some View {
    finderPointerHighlight(shape: RoundedRectangle(cornerRadius: 7), enabled: enabled)
  }
  func finderCellBounds(_ address: FolderAddress) -> some View {
    anchorPreference(key: MarqueeAnchors.self, value: .bounds) { .init(cells: [address: $0]) }
  }
  func finderMarqueeArea(_ enabled: Bool = true) -> some View {
    transformAnchorPreference(key: MarqueeAnchors.self, value: .bounds) { layout, anchor in
      if enabled { layout.areas.append(anchor) }
    }
  }
  func finderMarqueeExclusion() -> some View {
    transformAnchorPreference(key: MarqueeAnchors.self, value: .bounds) { $0.exclusions.append($1) }
  }
}

private struct FinderPointerHighlight<S: Shape>: ViewModifier {
  let shape: S
  let enabled: Bool
  @Environment(\.isEnabled) private var isEnabled
  @Environment(\.finderSurfaceActive) private var active
  @Environment(\.accessibilityReduceMotion) private var reduceMotion
  @State private var hovering = false

  func body(content: Content) -> some View {
    content
      .overlay {
        shape.fill(Color.primary.opacity(0.07))
          .opacity(hovering && enabled && isEnabled && active ? 1 : 0)
          .animation(reduceMotion ? nil : .easeOut(duration: 0.13), value: hovering)
          .allowsHitTesting(false).accessibilityHidden(true)
      }
      .onHover { hovering = $0 }
      .onChange(of: active) { _, active in if !active { hovering = false } }
  }
}

struct PadMarquee: ViewModifier {
  var enabled: Bool
  @Binding var selection: Set<FolderAddress>
  var blocked: (CGPoint) -> Bool = { _ in false }
  var finished: (Set<FolderAddress>) -> Void
  @State private var rect: CGRect?
  @State private var initial: Set<FolderAddress>?

  func body(content: Content) -> some View {
    content.overlayPreferenceValue(MarqueeAnchors.self) { anchors in
      if enabled {
        GeometryReader { proxy in
          let cells = anchors.cells.mapValues { proxy[$0] }
          let areas = anchors.areas.map {
            proxy[$0].intersection(CGRect(origin: .zero, size: proxy.size))
          }
          let exclusions = anchors.exclusions.map { proxy[$0] }
          ZStack(alignment: .topLeading) {
            PointerDragSurface(
              start: { point, scenePoint in
                !blocked(scenePoint) && areas.contains { $0.contains(point) }
                  && !exclusions.contains { $0.contains(point) }
                  && !cells.values.contains { $0.contains(point) }
              },
              drag: { phase, origin, point, modifiers in
                if phase == .began { initial = selection }
                guard let initial else { return }
                if phase == .cancelled {
                  selection = initial
                  self.initial = nil
                  rect = nil
                  return
                }
                guard let area = areas.first(where: { $0.contains(origin) }) else {
                  selection = initial
                  self.initial = nil
                  rect = nil
                  return
                }
                let box = CGRect(
                  x: min(origin.x, point.x), y: min(origin.y, point.y),
                  width: abs(point.x - origin.x), height: abs(point.y - origin.y)
                ).intersection(area)
                let hits = Set(cells.compactMap { box.intersects($0.value) ? $0.key : nil })
                let next =
                  modifiers.contains(.command)
                  ? initial.symmetricDifference(hits)
                  : modifiers.contains(.shift) ? initial.union(hits) : hits
                if selection != next { selection = next }
                rect = phase == .ended ? nil : box
                if phase == .ended {
                  self.initial = nil
                  finished(next)
                }
              })
            if let rect, !rect.isNull {
              Rectangle().fill(Color.accentColor.opacity(0.16))
                .overlay(Rectangle().strokeBorder(Color.accentColor, lineWidth: 1))
                .frame(width: rect.width, height: rect.height).offset(x: rect.minX, y: rect.minY)
                .allowsHitTesting(false).accessibilityHidden(true)
            }
          }.frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
        }
        .allowsHitTesting(false)
        .accessibilityHidden(true)
      }
    }
    .onChange(of: enabled) { _, active in
      if !active {
        if let initial { selection = initial }
        initial = nil
        rect = nil
      }
    }
  }
}

private struct PointerDragSurface: UIViewRepresentable {
  var start: (CGPoint, CGPoint) -> Bool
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
      guard touch.type == .indirectPointer, let window else { return false }
      origin = touch.location(in: self)
      return bounds.contains(origin) && config?.start(origin, touch.location(in: window)) == true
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
  private static let log = Logger(subsystem: Credentials.namespace, category: "PadItemDrops")

  private final class DragCapture {
    let sessionID: UUID
    let type = Credentials.namespace.lowercased() + ".drag." + UUID().uuidString.lowercased()
    let items: [FinderItem]
    var systemSessionID: ObjectIdentifier?
    var finished = false

    init(sessionID: UUID, items: [FinderItem]) {
      self.sessionID = sessionID
      self.items = items
    }
  }
  weak var work: FinderWorkspace?
  let regions = NSHashTable<PadDropRegion>.weakObjects()
  private var armedDrag: DragCapture?
  private weak var armedTouch: UITouch?
  private weak var armedRecognizer: UIGestureRecognizer?
  private var systemDrag: DragCapture?
  private var localDrag: (recognizer: UIGestureRecognizer, capture: DragCapture)?
  private weak var hovering: PadDropRegion?
  private weak var pointerTarget: PadDropRegion?
  private var spring: Task<Void, Never>?
  private lazy var interaction = UIDropInteraction(delegate: self)
  fileprivate let folderGrips = NSHashTable<ColumnFolderGrip.Handle>.weakObjects()
  private weak var pressedFolderSource: PadDropRegion?
  private weak var pressedGrip: ColumnFolderGrip.Handle?
  private var pressOrigin = CGPoint.zero
  private var localPoint = CGPoint.zero
  private let badge = UILabel()
  private lazy var pointerHover: ItemPointerHover = {
    let hover = ItemPointerHover(target: self, action: #selector(pointerMoved(_:)))
    hover.allowedTouchTypes = [NSNumber(value: UITouch.TouchType.indirectPointer.rawValue)]
    hover.cancelsTouchesInView = false
    return hover
  }()
  private lazy var secondaryClick: SecondaryClickObserver = {
    let tap = SecondaryClickObserver(target: self, action: #selector(showContextSelection(_:)))
    tap.buttonMaskRequired = .secondary
    tap.allowedTouchTypes = [NSNumber(value: UITouch.TouchType.indirectPointer.rawValue)]
    tap.cancelsTouchesInView = false
    tap.delegate = self
    return tap
  }()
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
    guard event.type == .touches else { return false }
    if gestureRecognizer === secondaryClick { return event.buttonMask == .secondary }
    return gestureRecognizer === folderPress || event.buttonMask == .primary
  }
  func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer, shouldReceive touch: UITouch) -> Bool {
    guard localDrag == nil, let window = gestureRecognizer.view, let work, work.browserKeysAvailable,
      work.desktop.previewID == nil else { return false }
    if gestureRecognizer !== secondaryClick && armedTouch !== touch {
      armedDrag = nil
      armedTouch = nil
      armedRecognizer = nil
    }
    let point = touch.location(in: window)
    guard let source = region(at: point, sourcesOnly: true) else {
      if gestureRecognizer === primaryPan { Self.log.debug("Pointer down did not hit an item source") }
      return false
    }
    if gestureRecognizer === secondaryClick { return source.selectForPointer != nil }
    if gestureRecognizer === folderPress {
      guard touch.type == .direct, let folder = source.folder,
        let grip = folderGrips.allObjects.first(where: {
          $0.window === window && $0.folder == folder && $0.bounds.contains($0.convert(point, from: window))
        }) else { return false }
      guard touch.view?.isDescendant(of: grip) == true else { return false }
      pressOrigin = point
      pressedGrip = grip
      pressedFolderSource = source
    } else if touch.type != .indirectPointer { return false }
    guard let items = source.dragItems?(), !items.isEmpty else { return false }
    // Both the window recognizer and SwiftUI's drag provider use this group,
    // even if the source cell has updated by the time either path starts.
    armedDrag = DragCapture(sessionID: work.sessionID, items: items)
    armedTouch = touch
    armedRecognizer = gestureRecognizer
    Self.log.debug("Drag source armed with \(items.count) items, input \(touch.type.rawValue)")
    return true
  }
  func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer,
    shouldBeRequiredToFailBy other: UIGestureRecognizer) -> Bool {
    // Prioritize only the two inputs accepted above: a primary item drag and a
    // held column grip. Secondary clicks, other finger input and marquee pass through.
    gestureRecognizer !== secondaryClick && other !== secondaryClick
      && !(other is UIHoverGestureRecognizer) && other.view?.window === interaction.view
  }
  func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer,
    shouldRecognizeSimultaneouslyWith other: UIGestureRecognizer) -> Bool {
    gestureRecognizer === secondaryClick || other === secondaryClick || other is UIHoverGestureRecognizer
  }
  @objc private func showContextSelection(_ tap: UITapGestureRecognizer) {
    guard let window = tap.view, work?.browserKeysAvailable == true else { return }
    region(at: tap.location(in: window), sourcesOnly: true)?.selectForPointer?()
  }

  @objc private func pointerMoved(_ recognizer: UIHoverGestureRecognizer) {
    let point = recognizer.location(in: recognizer.view)
    let target: PadDropRegion?
    switch recognizer.state {
    case .began, .changed:
      if let work, work.browserKeysAvailable, work.desktop.previewID == nil, localDrag == nil,
         systemDrag?.systemSessionID == nil {
        target = blocksMarquee(at: point) ? nil : region(at: point, sourcesOnly: true)
      } else {
        target = nil
      }
    default:
      target = nil
    }
    #if DEBUG
    Self.log.debug("Item hover state=\(recognizer.state.rawValue) x=\(Int(point.x)) y=\(Int(point.y)) hit=\(target != nil)")
    #endif
    guard pointerTarget !== target else { return }
    clearPointerHover()
    pointerTarget = target
    target?.pointerHighlight?(true)
  }

  func clearPointerHover() {
    pointerTarget?.pointerHighlight?(false)
    pointerTarget = nil
  }

  @objc private func dragMoved(_ pan: UIGestureRecognizer) {
    guard let window = pan.view, let work, work.isCurrent else { return }
    let point = pan.location(in: window)
    var phase = pan.state
    // Keep the hold pending until the finger moves, or present the actions on a stationary release.
    if pan === folderPress && localDrag == nil {
      guard let grip = pressedGrip, grip.window === window, let source = pressedFolderSource,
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
      guard armedRecognizer === pan, let capture = armedDrag, !capture.finished, capture.systemSessionID == nil,
        capture.sessionID == work.sessionID, work.browserKeysAvailable, work.desktop.previewID == nil else {
        Self.log.debug("Local drag did not begin")
        return
      }
      if systemDrag !== capture { systemDrag = nil }
      clearPointerHover()
      clearHover()
      localDrag = (pan, capture)
      let picked = capture.items
      Self.log.debug("Local drag began with \(picked.count) items")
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
      guard let localDrag, localDrag.recognizer === pan, localDrag.capture.systemSessionID == nil else { return }
      let capture = localDrag.capture
      guard capture.sessionID == work.sessionID, work.browserKeysAvailable, work.desktop.previewID == nil
      else { reset(); return }
      localPoint = point
      badge.frame.origin = CGPoint(x: min(point.x + 10, window.bounds.width - badge.bounds.width),
                                   y: max(0, point.y - badge.bounds.height - 6))
      _ = updateHover(items: capture.items, at: point, work: work) { [weak self] in
        guard let self, self.localDrag?.capture === capture, capture.systemSessionID == nil,
          capture.sessionID == work.sessionID, work.browserKeysAvailable else { return nil }
        return self.localPoint
      }
    case .ended:
      guard let localDrag, localDrag.recognizer === pan else { return }
      let capture = localDrag.capture
      stopLocalDrag()
      guard capture.systemSessionID == nil else { return }
      let target = region(at: point)
      Self.log.debug("Local drag ended at target priority \(target?.priority ?? -1)")
      if target?.folder == nil && systemDrag === capture { return }
      finish(capture, to: target?.folder, work: work)
    case .cancelled, .failed:
      if localDrag?.recognizer === pan {
        Self.log.debug("Local drag cancelled, UIKit provider prepared \(self.systemDrag === self.localDrag?.capture)")
        stopLocalDrag()
      }
    default: break
    }
  }
  func attach(to window: UIWindow?, work: FinderWorkspace) {
    self.work = work
    if interaction.view === window && primaryPan.view === window
      && folderPress.view === window && secondaryClick.view === window && pointerHover.view === window { return }
    folderPress.view?.removeGestureRecognizer(folderPress)
    primaryPan.view?.removeGestureRecognizer(primaryPan)
    secondaryClick.view?.removeGestureRecognizer(secondaryClick)
    pointerHover.view?.removeGestureRecognizer(pointerHover)
    interaction.view?.removeInteraction(interaction)
    reset()
    window?.addInteraction(interaction)
    window?.addGestureRecognizer(primaryPan)
    window?.addGestureRecognizer(folderPress)
    window?.addGestureRecognizer(secondaryClick)
    window?.addGestureRecognizer(pointerHover)
    if window != nil { Self.log.debug("Attached window drag and drop recognizers") }
  }
  func begin(_ items: [FinderItem], work: FinderWorkspace, source: FolderAddress? = nil) -> NSItemProvider {
    let provider = NSItemProvider()
    guard work.browserKeysAvailable, !items.isEmpty else { return provider }
    let capture: DragCapture
    // The pan may already have cancelled when SwiftUI asks for the provider.
    // Keep the capture while UIKit still holds that touch, or the pan owns it.
    if let armedDrag, let source, armedDrag.items.contains(where: { $0.id == source }),
      localDrag?.capture === armedDrag || armedTouch.map({ $0.phase != .ended }) == true {
      capture = armedDrag
    } else {
      guard localDrag == nil else { return provider }
      capture = DragCapture(sessionID: work.sessionID, items: items)
    }
    guard capture.sessionID == work.sessionID, !capture.finished else { return provider }
    if systemDrag !== capture { clearHover() }
    systemDrag = capture
    Self.log.debug("UIKit drag provider prepared with \(capture.items.count) items, window pan active \(self.localDrag?.capture === capture)")
    provider.registerDataRepresentation(forTypeIdentifier: capture.type, visibility: .ownProcess) {
      done in
      done(Data(), nil)
      return nil
    }
    return provider
  }
  private func origin(_ session: UIDropSession) -> DragCapture? {
    guard let work, work.browserKeysAvailable, let capture = systemDrag,
      !capture.finished, work.sessionID == capture.sessionID else { return nil }
    guard let local = session.localDragSession else {
      Self.log.debug("UIKit drag rejected without a local session")
      return nil
    }
    guard capture.systemSessionID == nil || capture.systemSessionID == ObjectIdentifier(local) else {
      Self.log.debug("UIKit drag rejected for a different local session")
      return nil
    }
    guard session.items.contains(where: { $0.itemProvider.registeredTypeIdentifiers.contains(capture.type) })
    else {
      Self.log.debug("UIKit drag rejected without the capture type")
      return nil
    }
    if capture.systemSessionID == nil {
      capture.systemSessionID = ObjectIdentifier(local)
      clearPointerHover()
      clearHover()
      badge.removeFromSuperview()
      Self.log.debug("UIKit claimed drag with \(capture.items.count) items")
    }
    return capture
  }
  private func region(at point: CGPoint, sourcesOnly: Bool = false) -> PadDropRegion? {
    var best: PadDropRegion?
    for view in regions.allObjects where view.window === interaction.view && view.active && view.containsScenePoint(point) {
      if sourcesOnly && view.dragItems == nil { continue }
      if !sourcesOnly && view.dragItems != nil && view.folder == nil { continue }
      if best == nil || view.priority > best!.priority { best = view }
    }
    return best
  }
  func blocksMarquee(at point: CGPoint) -> Bool {
    regions.allObjects.contains {
      $0.window === interaction.view && $0.active && $0.priority >= 40 && $0.containsScenePoint(point)
    }
  }
  func clearHover() {
    spring?.cancel()
    spring = nil
    hovering?.highlight(false)
    hovering = nil
  }
  func reset() {
    pressedGrip = nil
    pressedFolderSource = nil
    armedDrag = nil
    armedTouch = nil
    armedRecognizer = nil
    systemDrag = nil
    stopLocalDrag()
    clearPointerHover()
    clearHover()
  }

  private func stopLocalDrag() {
    if let capture = localDrag?.capture, capture.systemSessionID == nil { clearHover() }
    localDrag = nil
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
    if let local = session.localDragSession, systemDrag?.systemSessionID == ObjectIdentifier(local) {
      clearHover()
    }
  }
  func dropInteraction(_ interaction: UIDropInteraction, sessionDidEnd session: UIDropSession) {
    guard let capture = systemDrag, let local = session.localDragSession,
      capture.systemSessionID == ObjectIdentifier(local) else { return }
    capture.finished = true
    systemDrag = nil
    if localDrag?.capture === capture { stopLocalDrag() }
    clearHover()
  }
  func dropInteraction(_ interaction: UIDropInteraction, performDrop session: UIDropSession) {
    guard let origin = origin(session), let work else { return }
    let target = interaction.view.flatMap { region(at: session.location(in: $0)) }
    Self.log.debug("UIKit drag ended at target priority \(target?.priority ?? -1)")
    finish(origin, to: target?.folder, work: work)
  }
  private func finish(_ capture: DragCapture, to folder: FolderAddress?, work: FinderWorkspace) {
    guard !capture.finished else { return }
    // UIKit and the local recognizer can both report release. Consume the
    // shared capture on the main actor before scheduling the transfer.
    capture.finished = true
    if systemDrag === capture { systemDrag = nil }
    if localDrag?.capture === capture { stopLocalDrag() }
    clearHover()
    let sessionID = capture.sessionID
    let items = capture.items
    guard let folder, work.isCurrent, work.sessionID == sessionID, work.desktop.previewID == nil
    else { return }
    let operation = work.dropOperation(items, into: folder)
    guard operation == .move || operation == .copy else {
      Self.log.debug("Drop refused by the destination policy")
      return
    }
    Self.log.debug("Submitting drop with \(items.count) items, operation \(operation.rawValue)")
    work.run {
      try work.checkSession()
      guard work.sessionID == sessionID else { throw CancellationError() }
      try await work.transfer(items, to: folder, copy: operation == .copy)
      Self.log.debug("Drop submission returned")
    }
  }
}

private final class SecondaryClickObserver: UITapGestureRecognizer {
  override func canPrevent(_ preventedGestureRecognizer: UIGestureRecognizer) -> Bool { false }
  override func canBePrevented(by preventingGestureRecognizer: UIGestureRecognizer) -> Bool { false }
}

private final class ItemPointerHover: UIHoverGestureRecognizer {
  override func canPrevent(_ preventedGestureRecognizer: UIGestureRecognizer) -> Bool { false }
  override func canBePrevented(by preventingGestureRecognizer: UIGestureRecognizer) -> Bool { false }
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
  var active = true
  var folder: FolderAddress?
  var dragItems: (() -> [FinderItem])?
  var selectForPointer: (() -> Void)?
  var priority = 0
  var focusOnly = false
  var enter: (() -> Void)?
  var highlight: (Bool) -> Void = { _ in }
  var pointerHighlight: ((Bool) -> Void)?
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
  let active: Bool
  let dragItems: (() -> [FinderItem])?
  let selectForPointer: (() -> Void)?
  let enter: (() -> Void)?, highlight: (Bool) -> Void
  let pointerHighlight: ((Bool) -> Void)?
  func makeUIView(context: Context) -> PadDropRegion {
    let view = PadDropRegion()
    view.isUserInteractionEnabled = false
    updateUIView(view, context: context)
    work.itemDrops.regions.add(view)
    return view
  }
  func updateUIView(_ view: PadDropRegion, context: Context) {
    view.active = active
    view.dragItems = dragItems
    view.selectForPointer = selectForPointer
    view.folder = folder; view.priority = priority; view.focusOnly = focusOnly
    view.enter = enter; view.highlight = highlight
    view.pointerHighlight = pointerHighlight
  }
}

extension View {
  @ViewBuilder func finderItemDrag(
    _ item: FinderItem, selected: Set<FolderAddress>,
    sequence: @autoclosure @escaping () -> [FinderItem], work: FinderWorkspace,
    pointerHighlight: Bool,
    selectForPointer: (() -> Void)? = nil,
    enter: @escaping () -> Void
  ) -> some View {
    if UIDevice.current.userInterfaceIdiom == .pad {
      let dragItems = { item.actionItems(in: sequence(), selected: selected) }
      onDrag {
        work.itemDrops.begin(dragItems(), work: work, source: item.id)
      } preview: {
        VStack {
          Image("File-" + item.iconName).resizable().scaledToFit().frame(width: 48, height: 48)
          let count = selected.contains(item.id) ? selected.count : 1
          Text(count > 1 ? "已選取 \(count) 個項目" : item.name).font(.caption).lineLimit(1)
        }.padding(6)
      }.finderFolderDrop(
        item.entry.isFolder ? item.address : nil, work: work, priority: 30, dragItems: dragItems,
        selectForPointer: selectForPointer, pointerHighlight: pointerHighlight,
        enter: item.entry.isFolder ? enter : nil)
    } else {
      self
    }
  }
  @ViewBuilder func finderFolderDrop(
    _ folder: FolderAddress?, work: FinderWorkspace,
    priority: Int = 20, focusOnly: Bool = false, dragItems: (() -> [FinderItem])? = nil,
    selectForPointer: (() -> Void)? = nil,
    pointerHighlight: Bool = false,
    enter: (() -> Void)? = nil
  ) -> some View {
    if UIDevice.current.userInterfaceIdiom == .pad {
      modifier(
        FinderFolderDrop(
          folder: folder, work: work, priority: priority, focusOnly: focusOnly, dragItems: dragItems,
          selectForPointer: selectForPointer, pointerHighlight: pointerHighlight, enter: enter))
    } else {
      self
    }
  }
}
private struct FinderFolderDrop: ViewModifier {
  let folder: FolderAddress?, work: FinderWorkspace, priority: Int, focusOnly: Bool
  let dragItems: (() -> [FinderItem])?
  let selectForPointer: (() -> Void)?
  let pointerHighlight: Bool
  let enter: (() -> Void)?
  @Environment(\.finderSurfaceActive) private var active
  @Environment(\.isEnabled) private var isEnabled
  @Environment(\.accessibilityReduceMotion) private var reduceMotion
  @State private var targeted = false
  @State private var pointerInside = false
  func body(content: Content) -> some View {
    content.background {
      DropBounds(
        work: work, folder: folder, priority: priority, focusOnly: focusOnly, active: active,
        dragItems: dragItems, selectForPointer: selectForPointer, enter: enter,
        highlight: { targeted = $0 },
        pointerHighlight: dragItems == nil ? nil : { pointerInside = $0 }
      ).allowsHitTesting(false).accessibilityHidden(true)
    }.overlay {
      if dragItems != nil {
        RoundedRectangle(cornerRadius: 7).fill(Color.primary.opacity(0.07))
          .opacity(pointerInside && pointerHighlight && active && isEnabled ? 1 : 0)
          .animation(reduceMotion ? nil : .easeOut(duration: 0.13), value: pointerInside)
          .allowsHitTesting(false).accessibilityHidden(true)
      }
      if targeted {
        RoundedRectangle(cornerRadius: 7).strokeBorder(Color.accentColor, lineWidth: 2)
          .allowsHitTesting(false).accessibilityHidden(true)
      }
    }
  }
}
