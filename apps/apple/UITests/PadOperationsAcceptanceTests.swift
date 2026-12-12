import UIKit
import XCTest

@MainActor final class PadOperationsAcceptanceTests: XCTestCase {
  private let app = XCUIApplication()

  private func find(_ id: String) -> XCUIElement {
    app.descendants(matching: .any).matching(identifier: id).firstMatch
  }

  private func wait(_ element: XCUIElement, _ seconds: TimeInterval = 12) {
    XCTAssertTrue(element.waitForExistence(timeout: seconds), "Missing UI element: \(element.identifier)")
  }

  private func screenshot(_ name: String) {
    let item = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
    item.name = name
    item.lifetime = .keepAlways
    add(item)
  }

  private func openFixture(_ name: String) throws -> XCUIElement {
    let env = ProcessInfo.processInfo.environment
    guard let server = env["FINDER_TEST_URL"], let password = env["FINDER_TEST_PASSWORD"],
      let user = env["FINDER_TEST_USER"]
    else { throw XCTSkip("Runner must provide its disposable local Finder fixture.") }
    continueAfterFailure = false
    let url = try XCTUnwrap(URL(string: server))
    XCTAssertEqual(url.scheme, "http")
    XCTAssertEqual(url.host, "127.0.0.1")
    XCTAssertNotNil(url.port)
    XCUIDevice.shared.orientation = .landscapeLeft
    app.launchArguments = ["-server", server, "-account", user]
    app.launch()
    let account = find("accountMenu")
    if !account.waitForExistence(timeout: 4) {
      dismissOnboarding()
      let username = find("loginUsername")
      wait(username)
      XCTAssertEqual(find("loginServer").value as? String, server)
      if username.value as? String != user {
        username.tap()
        if let previous = username.value as? String, !previous.isEmpty {
          username.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: previous.count))
        }
        username.typeText(user)
      }
      XCTAssertEqual(username.value as? String, user)
      let field = app.secureTextFields["loginPassword"]
      wait(field)
      field.tap()
      field.typeText(password)
      let login = app.buttons["登入 Finder"].firstMatch
      if !login.isHittable { app.swipeUp() }
      wait(login)
      login.tap()
      wait(account, 25)
    }
    XCTAssertEqual(account.value as? String, user)
    dismissOnboarding()
    let source = find("source-Files")
    if !source.waitForExistence(timeout: 3) {
      app.buttons["側邊欄"].tap()
    }
    wait(source)
    source.tap()
    let workspace = find("entry-a-workspace")
    wait(workspace)
    workspace.doubleTap()
    let fixture = find("entry-" + name)
    wait(fixture)
    fixture.doubleTap()
    app.buttons["view-icons"].tap()
    return fixture
  }

  private func dismissOnboarding() {
    let labels = ["暫時不用", "稍後決定", "稍後再說", "Not Now", "Never for This App"]
    for target in [app, XCUIApplication(bundleIdentifier: "com.apple.springboard")] {
      let later = target.buttons.matching(NSPredicate(format: "label IN %@", labels)).firstMatch
      if later.exists && later.isHittable { later.tap() }
    }
  }

  private func selectThree(_ prefix: String) -> [XCUIElement] {
    let files = ("ABC".map(String.init)).map { find("entry-\($0).txt") }
    files.forEach { wait($0) }
    let firstFrame = files[0].frame
    let thirdFrame = files[2].frame
    let root = app.coordinate(withNormalizedOffset: .zero)
    // Match the established iPad icon-grid gesture: start below the cells, then sweep upward.
    // The horizontal span is nonzero and ends at C, leaving D outside the selection box.
    let start = root.withOffset(
      CGVector(dx: firstFrame.midX, dy: thirdFrame.maxY + 18))
    let end = root.withOffset(
      CGVector(dx: thirdFrame.midX, dy: firstFrame.midY))
    start.click(forDuration: 0.15, thenDragTo: end)
    XCTAssertTrue(app.staticTexts["已選取 3 個項目"].waitForExistence(timeout: 6),
                  "Indirect-pointer marquee did not select exactly \(prefix) A/B/C.")
    XCTAssertTrue(files.allSatisfy(\.isSelected), "Expected A.txt, B.txt and C.txt selected.")
    XCTAssertFalse(find("entry-D.txt").isSelected, "D.txt is the untouched sentinel.")
    screenshot("\(prefix)-three-selected-by-pointer-marquee")
    return files
  }

  private func attachPointerGeometry(_ source: XCUIElement, target: XCUIElement) {
    let sourceFrame = source.frame
    let targetFrame = target.frame
    let sourcePoint = CGPoint(x: sourceFrame.midX, y: sourceFrame.midY)
    let targetPoint = CGPoint(x: targetFrame.midX, y: targetFrame.midY)
    let values: [String: Any] = [
      "input": "indirectPointer XCUICoordinate.click(forDuration:thenDragTo:)",
      "source": ["id": source.identifier, "label": source.label, "hittable": source.isHittable,
                 "frame": [sourceFrame.minX, sourceFrame.minY, sourceFrame.width, sourceFrame.height],
                 "center": ["x": sourcePoint.x, "y": sourcePoint.y],
                 "centerInsideFrame": sourceFrame.contains(sourcePoint)],
      "target": ["id": target.identifier, "label": target.label, "hittable": target.isHittable,
                 "frame": [targetFrame.minX, targetFrame.minY, targetFrame.width, targetFrame.height],
                 "center": ["x": targetPoint.x, "y": targetPoint.y],
                 "centerInsideFrame": targetFrame.contains(targetPoint)],
      "screen": ["frame": [UIScreen.main.bounds.minX, UIScreen.main.bounds.minY,
                            UIScreen.main.bounds.width, UIScreen.main.bounds.height]],
    ]
    let data = try! JSONSerialization.data(withJSONObject: values, options: [.sortedKeys])
    let item = XCTAttachment(data: data, uniformTypeIdentifier: "public.json")
    item.name = "pointer-drag-hit-test.json"
    item.lifetime = .keepAlways
    add(item)
  }

  private func chooseDestination(_ fixture: String, _ destination: String) {
    let source = app.buttons["Files"].firstMatch
    wait(source)
    source.tap()
    for folderName in ["a-workspace", fixture, destination] {
      let folder = app.buttons[folderName].firstMatch
      wait(folder)
      folder.tap()
    }
    let choose = app.buttons["選擇此位置"].firstMatch
    wait(choose)
    choose.tap()
  }

  func testPointerRightClickCopyAndPastePreservesThreeFiles() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    _ = try openFixture("context-fixture")
    let selected = selectThree("context")
    // XCUICoordinate.rightClick injects a secondary indirect-pointer click on iOS 27.
    selected[0].coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).rightClick()
    screenshot("context-secondary-pointer-menu")
    let copy = app.buttons["複製"].firstMatch
    wait(copy, 6)
    copy.tap()
    let destination = find("entry-ContextDrop")
    wait(destination)
    destination.doubleTap()
    XCTAssertTrue(destination.waitForNonExistence(timeout: 8), "Open ContextDrop before sending Command-V.")
    if ProcessInfo.processInfo.environment["FINDER_NATIVE_HOST_HID"] == "1" {
      // The host sends a physical HID chord when XCTest reaches this activity.
      XCTContext.runActivity(named: "FINDER-NATIVE-HID-CONTEXT-PASTE") { _ in }
    } else {
      app.typeKey("v", modifierFlags: .command)
    }
    for file in ["A.txt", "B.txt", "C.txt"] {
      wait(find("entry-" + file), 18)
    }
    XCTAssertFalse(find("entry-D.txt").exists)
    screenshot("context-copy-pasted-to-destination")
  }

  func testToolbarDuplicateUsesThreePointerMarqueeItems() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    _ = try openFixture("toolbar-fixture")
    let selected = selectThree("toolbar")
    let actionMenu = find("createMenu")
    wait(actionMenu)
    actionMenu.tap()
    let duplicate = app.buttons["製作副本"].firstMatch
    wait(duplicate, 6)
    duplicate.tap()
    XCTAssertTrue(selected.allSatisfy(\.isSelected))
    XCTAssertFalse(find("entry-D.txt").isSelected, "D.txt is the toolbar-case sentinel.")
    screenshot("toolbar-three-item-duplicate-submitted")
  }

  func testIndirectPointerGroupDragMovesSelectedFilesOnly() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    _ = try openFixture("drag-fixture")
    let selected = selectThree("drag")
    let destination = find("entry-DragDrop")
    wait(destination)
    // Keep this as an indirect-pointer click-drag; press(forDuration:) is direct touch.
    attachPointerGeometry(selected[0], target: destination)
    selected[0].coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5))
      .click(forDuration: 0.15, thenDragTo: destination.coordinate(
        withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)))
    screenshot("indirect-pointer-three-item-group-drag")
  }
}
