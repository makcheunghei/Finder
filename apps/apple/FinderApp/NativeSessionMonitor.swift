import SwiftUI

// A full-screen cover can present Quick Look above the SwiftUI root. Cover the
// actual scene while suspended or awaiting its foreground access check.
@MainActor private final class SceneShield {
  weak var scene: UIWindowScene?
  private var window: UIWindow?
  private var covered = false
  func attach(_ scene: UIWindowScene?) {
    guard let scene, self.scene !== scene else { return }
    window?.isHidden = true
    window = nil
    self.scene = scene
    if covered { show() }
  }
  func show() {
    covered = true
    guard let scene, window == nil else { return }
    let shield = UIWindow(windowScene: scene)
    let controller = UIViewController()
    controller.view.backgroundColor = .systemBackground
    controller.view.accessibilityLabel = "正在驗證帳戶權限"
    controller.view.isAccessibilityElement = true
    controller.view.accessibilityViewIsModal = true
    shield.rootViewController = controller
    shield.windowLevel = .alert + 1
    shield.isHidden = false
    window = shield
  }
  func hide() {
    covered = false
    window?.isHidden = true
    window = nil
  }
}

private struct SceneReader: UIViewRepresentable {
  let shield: SceneShield
  final class Reader: UIView {
    weak var shield: SceneShield?
    override func didMoveToWindow() {
      super.didMoveToWindow()
      shield?.attach(window?.windowScene)
    }
  }
  func makeUIView(context: Context) -> Reader {
    let reader = Reader()
    reader.shield = shield
    return reader
  }
  func updateUIView(_ reader: Reader, context: Context) {
    shield.attach(reader.window?.windowScene)
  }
}

struct NativeSessionMonitor: ViewModifier {
  let sessions: NativeSessionHost
  let ready: Bool
  @Environment(\.scenePhase) private var phase
  @State private var shield = SceneShield()

  func body(content: Content) -> some View {
    content.background(SceneReader(shield: shield).allowsHitTesting(false))
      .onChange(of: phase) { _, next in
        if next != .active, sessions.current.profile != nil { shield.show() }
      }
      .task(id: phase) {
        guard phase == .active else { return }
        let client = sessions.current
        if ready, client.profile != nil {
          shield.show()
          await client.refreshAccess()
        } else if ready, client.connectionIssue != nil {
          await client.resume()
        }
        // Allow UIKit to dismiss an obsolete preview scene before uncovering Finder.
        guard !Task.isCancelled else { return }
        if sessions.current !== client { try? await Task.sleep(for: .milliseconds(300)) }
        guard !Task.isCancelled else { return }
        shield.hide()
        FinderLocation.signal()
        while !Task.isCancelled {
          do { try await Task.sleep(for: .seconds(60)) } catch { return }
          await sessions.current.refreshAccess()
        }
      }
      .onDisappear { shield.hide() }
  }
}
