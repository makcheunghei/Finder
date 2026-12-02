import SwiftUI
import UIKit

/// One available Finder action in the current keyboard context.
struct PadKey {
  let title: String, input: String, modifiers: UIKeyModifierFlags
  let perform: () -> Void
  var isGetInfo: Bool { input == "i" && modifiers == .command }
  init(
    _ title: String, _ input: String, _ modifiers: UIKeyModifierFlags = [],
    _ perform: @escaping () -> Void
  ) {
    self.title = title
    self.input = input
    self.modifiers = modifiers
    self.perform = perform
  }
}

struct PadSelection<ID: Hashable> {
  var cursor: ID?
  var anchor: ID?

  mutating func move<Item: Identifiable>(
    by offset: Int, extending: Bool, through items: [Item], selected: Set<ID>
  ) -> Set<ID> where Item.ID == ID {
    guard !items.isEmpty else { return [] }
    let current =
      items.firstIndex { $0.id == cursor } ?? items.firstIndex { selected.contains($0.id) }
    let next =
      current.map { min(items.count - 1, max(0, $0 + offset)) }
      ?? (offset > 0 ? 0 : items.count - 1)
    cursor = items[next].id
    guard extending else {
      anchor = cursor
      return [items[next].id]
    }
    let start = items.firstIndex { $0.id == anchor } ?? current ?? next
    anchor = items[start].id
    return Set(items[min(start, next)...max(start, next)].map(\.id))
  }
}

extension View {
  @ViewBuilder func padKeys(active: @autoclosure @escaping () -> Bool, _ bindings: () -> [PadKey])
    -> some View
  {
    background {
      if active() && UIDevice.current.userInterfaceIdiom == .pad {
        let keys = bindings()
        PadKeyboard(keys: keys, enabled: active).frame(width: 0, height: 0)
          .allowsHitTesting(false).accessibilityHidden(true)
      }
    }
  }
}

/// Give Get Info one entry in the iPad main menu. The system text-style menu
/// otherwise reserves Command-I for Italic before the file browser is visible.
final class PadMenuDelegate: UIResponder, UIApplicationDelegate {
  override func buildMenu(with builder: UIMenuBuilder) {
    super.buildMenu(with: builder)
    guard UIDevice.current.userInterfaceIdiom == .pad, builder.system === UIMenuSystem.main else {
      return
    }
    builder.replaceChildren(ofMenu: .textStyle) { children in
      children.filter {
        ($0 as? UICommand)?.action != #selector(UIResponderStandardEditActions.toggleItalics(_:))
      }
    }
    let info = UIKeyCommand(
      input: "i", modifierFlags: .command, action: #selector(UIViewController.showFinderInfo(_:)))
    info.title = "取得資料"
    info.wantsPriorityOverSystemBehavior = true
    builder.insertChild(UIMenu(options: .displayInline, children: [info]), atEndOfMenu: .file)
  }
}

/// Register on this window's responder chain so moving UIKit focus between rows and toolbar
/// buttons preserves file commands. SwiftUI removes the scope when a modal or editor takes over.
private struct PadKeyboard: UIViewRepresentable {
  let keys: [PadKey]
  let enabled: () -> Bool
  func makeUIView(context: Context) -> Scope { Scope() }
  func updateUIView(_ view: Scope, context: Context) {
    view.enabled = enabled
    view.update(keys)
  }
  static func dismantleUIView(_ view: Scope, coordinator: ()) { view.update([]) }

  final class Scope: UIView {
    var enabled: () -> Bool = { false }
    private var bindings: [PadKey] = []
    private var installed: [UIKeyCommand] = []
    private weak var owner: UIViewController?
    fileprivate static let active = NSMapTable<UIWindow, Scope>.weakToWeakObjects()
    override init(frame: CGRect) {
      super.init(frame: frame)
      let center = NotificationCenter.default
      for notification in [
        UITextField.textDidBeginEditingNotification, UITextView.textDidBeginEditingNotification,
      ] {
        center.addObserver(
          self, selector: #selector(editingBegan(_:)), name: notification, object: nil)
      }
      for notification in [
        UITextField.textDidEndEditingNotification, UITextView.textDidEndEditingNotification,
        UIWindow.didBecomeKeyNotification,
      ] {
        center.addObserver(self, selector: #selector(refreshLater), name: notification, object: nil)
      }
    }
    required init?(coder: NSCoder) { nil }

    func update(_ keys: [PadKey]) {
      let changed = !bindings.elementsEqual(keys) {
        $0.input == $1.input && $0.modifiers == $1.modifiers && $0.title == $1.title
      }
      bindings = keys
      if changed { uninstall() }
      if !keys.isEmpty { install() } else if isFirstResponder { resignFirstResponder() }
    }
    override func willMove(toWindow newWindow: UIWindow?) {
      if newWindow !== window { uninstall() }
      super.willMove(toWindow: newWindow)
    }
    override func didMoveToWindow() {
      super.didMoveToWindow()
      refreshLater()
    }

    private func available(in window: UIWindow) -> Bool {
      guard enabled(), window.isKeyWindow, !bindings.isEmpty else { return false }
      var front = window.rootViewController
      while let next = front?.presentedViewController, !next.isBeingDismissed { front = next }
      if let front, !isDescendant(of: front.view) { return false }
      return !Self.textIsEditing(in: window)
    }
    private static func textIsEditing(in view: UIView) -> Bool {
      if view.isFirstResponder, view is UITextInput { return true }
      return view.subviews.contains { textIsEditing(in: $0) }
    }
    @objc private func editingBegan(_ note: Notification) {
      if let editor = note.object as? UIView, editor.window === window { uninstall() }
    }
    @objc private func refreshLater() {
      DispatchQueue.main.async { [weak self] in self?.install() }
    }
    private func install() {
      guard installed.isEmpty, let window, available(in: window) else { return }
      var responder = next
      while responder != nil && !(responder is UIViewController) { responder = responder?.next }
      guard let controller = responder as? UIViewController else { return }
      Self.active.object(forKey: window)?.uninstall()
      Self.active.setObject(self, forKey: window)
      owner = controller
      for key in bindings where !key.isGetInfo {
        let command = UIKeyCommand(
          input: key.input, modifierFlags: key.modifiers,
          action: #selector(UIViewController.performFinderKeyboardCommand(_:)))
        command.title = key.title
        command.discoverabilityTitle = key.title
        command.wantsPriorityOverSystemBehavior = true
        controller.addKeyCommand(command)
        installed.append(command)
      }
      UIMenuSystem.main.setNeedsRebuild()
    }
    private func uninstall() {
      if let owner {
        for command in installed { owner.removeKeyCommand(command) }
        if let window = owner.viewIfLoaded?.window, Self.active.object(forKey: window) === self {
          Self.active.removeObject(forKey: window)
        }
      }
      installed.removeAll()
      owner = nil
    }
    fileprivate func showInfo() {
      guard let window, available(in: window) else { return }
      bindings.first(where: \.isGetInfo)?.perform()
    }
    fileprivate func perform(_ command: UIKeyCommand) {
      guard let window, available(in: window) else { return }
      bindings.first { $0.input == command.input && $0.modifiers == command.modifierFlags }?
        .perform()
    }
  }
}

extension UIViewController {
  @objc fileprivate func showFinderInfo(_ sender: Any?) {
    if let window = viewIfLoaded?.window {
      PadKeyboard.Scope.active.object(forKey: window)?.showInfo()
    }
  }

  @objc fileprivate func performFinderKeyboardCommand(_ command: UIKeyCommand) {
    if let window = viewIfLoaded?.window {
      PadKeyboard.Scope.active.object(forKey: window)?.perform(command)
    }
  }
}
