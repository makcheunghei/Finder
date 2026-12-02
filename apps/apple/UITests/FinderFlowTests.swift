import XCTest

@MainActor
final class FinderFlowTests: XCTestCase {
  func testPasswordSourceAndRecoverableDelete() throws {
    let environment = ProcessInfo.processInfo.environment
    guard let server = environment["FINDER_TEST_URL"],
      let password = environment["FINDER_TEST_PASSWORD"]
    else {
      throw XCTSkip("Supply a Finder test server and a disposable account.")
    }
    continueAfterFailure = false
    let app = XCUIApplication()
    app.launchArguments = [
      "-server", server, "-account", environment["FINDER_TEST_USER"] ?? "finder-test",
    ]
    app.launch()
    let source = element("source-Files", in: app)
    func dismissPasswordPrompt() {
      for label in ["稍後決定", "Not Now", "Never for This App"] {
        let later = app.buttons[label]
        if later.exists && later.isHittable {
          later.tap()
          return
        }
      }
    }
    dismissPasswordPrompt()
    if !source.waitForExistence(timeout: 3) {
      let passwordField = app.secureTextFields["密碼"]
      XCTAssertTrue(passwordField.waitForExistence(timeout: 10))
      passwordField.tap()
      passwordField.typeText(password)
      app.buttons["登入 Finder"].tap()
    }
    XCTAssertTrue(source.waitForExistence(timeout: 15))
    dismissPasswordPrompt()
    app.terminate()
    app.launch()
    XCTAssertTrue(source.waitForExistence(timeout: 12), "The session should resume from Keychain")
    dismissPasswordPrompt()
    source.tap()
    let create = element("createMenu", in: app)
    if !create.waitForExistence(timeout: 2) {
      dismissPasswordPrompt()
      if source.exists && source.isHittable { source.tap() }
    }
    XCTAssertTrue(
      create.waitForExistence(timeout: 10), "The writable source should show file actions")
    dismissPasswordPrompt()
    create.tap()
    if app.buttons["稍後決定"].waitForExistence(timeout: 1) {
      dismissPasswordPrompt()
      create.tap()
    }
    element("新增資料夾", in: app).tap()
    let name = "native-" + UUID().uuidString.prefix(9).lowercased()
    let field = app.textFields["名稱"]
    field.tap()
    field.typeText(name)
    app.navigationBars["新增資料夾"].buttons["完成"].tap()
    let original = element("entry-" + name, in: app)
    XCTAssertTrue(original.waitForExistence(timeout: 15))
    original.press(forDuration: 1)
    app.buttons["移到回收筒"].tap()
    XCTAssertTrue(original.waitForNonExistence(timeout: 12))
    let trash = element("trashSidebar", in: app)
    if !trash.isHittable {
      app.navigationBars.buttons.element(boundBy: 0).tap()
    }
    XCTAssertTrue(trash.waitForExistence(timeout: 10))
    trash.tap()
    let removed = element("trash-" + name, in: app)
    XCTAssertTrue(removed.waitForExistence(timeout: 12))
    removed.tap()
    XCTAssertTrue(app.textFields["完整目的路徑（包括檔名）"].waitForExistence(timeout: 8))
    app.navigationBars["還原"].buttons["完成"].tap()
    XCTAssertTrue(removed.waitForNonExistence(timeout: 10))
    if !source.isHittable {
      app.navigationBars.buttons.element(boundBy: 0).tap()
    }
    source.tap()
    // Native lists expose visible rows. Reused test sources can have several screens of folders.
    for _ in 0..<6 where !original.waitForExistence(timeout: 1) {
      let start = app.coordinate(withNormalizedOffset: CGVector(dx: 0.72, dy: 0.76))
      let end = app.coordinate(withNormalizedOffset: CGVector(dx: 0.72, dy: 0.35))
      start.press(forDuration: 0.05, thenDragTo: end)
    }
    XCTAssertTrue(original.waitForExistence(timeout: 8))
  }

  func testLimitedSourceControls() throws {
    let env = ProcessInfo.processInfo.environment
    guard let address = env["FINDER_TEST_URL"], let user = env["FINDER_READER_USER"],
      let secret = env["FINDER_READER_PASSWORD"]
    else {
      throw XCTSkip("Supply the scoped read-only test account.")
    }
    continueAfterFailure = false
    let app = XCUIApplication()
    app.launchArguments = ["-server", address, "-account", user]
    app.launch()
    let source = element("source-Files", in: app)
    if !source.waitForExistence(timeout: 3) {
      let password = app.secureTextFields["密碼"]
      XCTAssertTrue(password.waitForExistence(timeout: 10))
      password.tap()
      password.typeText(secret)
      app.buttons["登入 Finder"].tap()
    }
    XCTAssertTrue(source.waitForExistence(timeout: 15))
    app.terminate()
    app.launch()
    XCTAssertTrue(source.waitForExistence(timeout: 12))
    XCTAssertFalse(element("source-Archive", in: app).exists)
    source.tap()
    let visible = element("entry-visible.txt", in: app)
    if !visible.waitForExistence(timeout: 3) {
      for label in ["稍後決定", "Not Now"] where app.buttons[label].exists { app.buttons[label].tap() }
      if source.exists && source.isHittable { source.tap() }
    }
    XCTAssertTrue(visible.waitForExistence(timeout: 10))
    XCTAssertFalse(element("createMenu", in: app).exists)
    visible.press(forDuration: 1)
    XCTAssertFalse(app.buttons["移到回收筒"].exists)
    XCTAssertFalse(app.buttons["重新命名"].exists)
  }

  private func element(_ identifier: String, in app: XCUIApplication) -> XCUIElement {
    app.descendants(matching: .any).matching(identifier: identifier).firstMatch
  }
}
