import UIKit
import XCTest

@testable import WebFinder

// Replay actual NSItemProviders at the same UIDropInteractionDelegate entry points used by UIKit.
@MainActor final class PadDragTests: XCTestCase {
  func testCancelledConsumedAndRetiredProvidersCannotDrop() async throws {
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_DRAG_QA"] == "1", let address = env["FINDER_TEST_URL"],
      URL(string: address)?.host == "127.0.0.1", let writer = env["FINDER_TEST_USER"],
      let password = env["FINDER_TEST_PASSWORD"], let reader = env["FINDER_READER_USER"],
      let readerPassword = env["FINDER_READER_PASSWORD"]
    else { throw XCTSkip("Requires the disposable drag QA accounts.") }

    let client = FinderClient()
    try await client.login(address: address, user: writer, password: password, otp: "")
    let work = FinderWorkspace(user: try XCTUnwrap(client.profile), client: client)
    let window = UIWindow(frame: CGRect(x: 0, y: 0, width: 160, height: 160))
    let drops = work.itemDrops
    drops.attach(to: window, work: work)
    let interaction = try XCTUnwrap(
      window.interactions.compactMap { $0 as? UIDropInteraction }.first)
    let target = PadDropRegion(frame: CGRect(x: 0, y: 0, width: 80, height: 80))
    target.folder = FolderAddress(source: "Files", path: "/工作文件")
    window.isHidden = false
    defer { window.isHidden = true }
    window.addSubview(target)
    drops.regions.add(target)
    let source = FinderItem.folder(.init(source: "Files", path: "/設計參考"))
    let first = Session(provider: drops.begin([source], work: work))
    XCTAssertTrue(drops.dropInteraction(interaction, canHandle: first))
    var opened = false
    var highlighted = false
    target.enter = { opened = true }
    target.highlight = { highlighted = $0 }
    XCTAssertEqual(drops.dropInteraction(interaction, sessionDidUpdate: first).operation, .move)
    XCTAssertTrue(highlighted)
    try await Task.sleep(for: .milliseconds(120))
    drops.dropInteraction(interaction, sessionDidExit: first)
    try await Task.sleep(for: .milliseconds(650))
    XCTAssertFalse(opened || highlighted)
    drops.dropInteraction(interaction, sessionDidEnd: first)
    XCTAssertFalse(drops.dropInteraction(interaction, canHandle: first))
    let active = Session(provider: drops.begin([source], work: work))
    XCTAssertTrue(drops.dropInteraction(interaction, canHandle: active))
    XCTAssertFalse(drops.dropInteraction(interaction, canHandle: first))
    // A copied provider alone cannot impersonate the live local gesture.
    let replay = Session(provider: active.items[0].itemProvider)
    XCTAssertFalse(drops.dropInteraction(interaction, canHandle: replay))
    // Releasing in space without a destination consumes the live payload without writing.
    active.point = CGPoint(x: 130, y: 130)
    drops.dropInteraction(interaction, performDrop: active)
    active.point = CGPoint(x: 40, y: 40)
    XCTAssertFalse(drops.dropInteraction(interaction, canHandle: active))
    let stale = Session(provider: drops.begin([source], work: work))
    XCTAssertTrue(drops.dropInteraction(interaction, canHandle: stale))
    try await client.login(address: address, user: reader, password: readerPassword, otp: "")
    XCTAssertNotEqual(work.sessionID, client.sessionGeneration)
    XCTAssertFalse(drops.dropInteraction(interaction, canHandle: stale))
    XCTAssertEqual(drops.dropInteraction(interaction, sessionDidUpdate: stale).operation, .cancel)
    drops.dropInteraction(interaction, performDrop: stale)
    let current = FinderWorkspace(user: try XCTUnwrap(client.profile), client: client)
    current.itemDrops.attach(to: window, work: current)
    XCTAssertFalse(current.itemDrops.dropInteraction(interaction, canHandle: stale))
    XCTAssertTrue(work.copies.jobs.isEmpty)
    XCTAssertTrue(current.copies.jobs.isEmpty)
  }

  private final class Session: NSObject, UIDropSession, UIDragSession {
    let items: [UIDragItem]
    var localContext: Any?
    var localDragSession: UIDragSession? { self }
    var progressIndicatorStyle = UIDropSessionProgressIndicatorStyle.none
    let progress = Progress(totalUnitCount: 1)
    let allowsMoveOperation = true, isRestrictedToDraggingApplication = true
    var point = CGPoint(x: 40, y: 40)
    init(provider: NSItemProvider) { items = [UIDragItem(itemProvider: provider)] }
    func location(in view: UIView) -> CGPoint { point }
    func hasItemsConforming(toTypeIdentifiers identifiers: [String]) -> Bool {
      identifiers.contains { items[0].itemProvider.hasItemConformingToTypeIdentifier($0) }
    }
    func canLoadObjects(ofClass aClass: any NSItemProviderReading.Type) -> Bool { false }
    func loadObjects(
      ofClass aClass: any NSItemProviderReading.Type,
      completion: @escaping ([any NSItemProviderReading]) -> Void
    ) -> Progress {
      completion([])
      return progress
    }
  }
}
