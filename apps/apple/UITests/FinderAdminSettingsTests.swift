import XCTest

@MainActor final class FinderAdminSettingsTests: XCTestCase {
  func testManageOrdinaryAccount() throws {
    let env = ProcessInfo.processInfo.environment
    guard let base = env["FINDER_ADMIN_TEST_URL"], let address = URL(string: base),
      ["127.0.0.1", "localhost"].contains(address.host),
      let password = env["FINDER_ADMIN_TEST_PASSWORD"]
    else { throw XCTSkip("Requires an isolated Finder administrator.") }
    continueAfterFailure = false
    let name = "000-settings-" + UUID().uuidString.prefix(7).lowercased()
    let app = XCUIApplication()
    app.launchArguments = ["-server", base, "-account", "finder-test"]
    app.launch()
    let menu = app.descendants(matching: .any)["accountMenu"].firstMatch
    if !menu.waitForExistence(timeout: 3) {
      let field = app.secureTextFields["密碼"].firstMatch
      XCTAssertTrue(field.waitForExistence(timeout: 12))
      field.tap()
      field.typeText(password)
      app.buttons["登入 Finder"].firstMatch.tap()
    }
    XCTAssertTrue(menu.waitForExistence(timeout: 15))
    for target in [XCUIApplication(bundleIdentifier: "com.apple.springboard"), app] {
      let later = target.buttons.matching(
        NSPredicate(format: "label IN %@", ["稍後決定", "Not Now", "Never for This App"])
      ).firstMatch
      if later.exists && later.isHittable { later.tap() }
    }
    if app.buttons["暫時不用"].exists { app.buttons["暫時不用"].tap() }
    // Password AutoFill can finish presenting after the Finder toolbar first appears.
    // Reopen the signed-in scene before exercising the file settings.
    app.terminate()
    app.launch()
    XCTAssertTrue(menu.waitForExistence(timeout: 15))
    menu.tap()
    app.buttons["設定"].firstMatch.tap()
    func reach(_ element: XCUIElement) {
      for _ in 0..<9 {
        if element.exists && element.isHittable { return }
        app.swipeUp()
      }
      XCTAssertTrue(element.exists && element.isHittable)
    }
    let add = app.buttons["新增普通帳戶"].firstMatch
    XCTAssertTrue(app.navigationBars["設定"].waitForExistence(timeout: 8))
    app.buttons["帳戶與權限"].firstMatch.tap()
    reach(add)
    add.tap()
    let userField = app.textFields["帳戶名稱"]
    userField.tap()
    userField.typeText(name)
    let newPassword = app.secureTextFields["新帳戶密碼"]
    newPassword.tap()
    newPassword.typeText("qa" + name.replacingOccurrences(of: "-", with: ""))
    XCTAssertGreaterThan((newPassword.value as? String)?.count ?? 0, 4)
    func confirmActor() {
      let alert = app.alerts["確認管理員身分"]
      XCTAssertTrue(alert.waitForExistence(timeout: 6))
      let actor = alert.secureTextFields.firstMatch
      actor.tap()
      actor.typeText(password)
      alert.buttons["確認"].tap()
    }
    app.navigationBars["新增普通帳戶"].buttons["建立帳戶"].tap()
    confirmActor()
    XCTAssertTrue(app.navigationBars["帳戶與權限"].waitForExistence(timeout: 12))
    let created = app.buttons["settings-member-" + name].firstMatch
    XCTAssertTrue(created.waitForExistence(timeout: 8))
    reach(created)
    created.tap()
    let remove = app.buttons["刪除帳戶…"]
    reach(remove)
    remove.tap()
    let confirm = app.buttons["確認刪除帳戶"]
    reach(confirm)
    confirm.tap()
    confirmActor()
    XCTAssertTrue(app.navigationBars["帳戶與權限"].waitForExistence(timeout: 12))
    app.navigationBars["帳戶與權限"].buttons.firstMatch.tap()
    XCTAssertTrue(created.waitForNonExistence(timeout: 8))
    let retention = app.buttons["settings-retention-Archive"].firstMatch
    reach(retention)
    retention.tap()
    let toggle = app.switches["自動清理回收筒"].firstMatch
    XCTAssertTrue(toggle.waitForExistence(timeout: 8))
    XCTAssertEqual(toggle.value as? String, "0")
    let control = toggle.switches.firstMatch.exists ? toggle.switches.firstMatch : toggle
    control.tap()
    XCTAssertEqual(toggle.value as? String, "1")
    let save = app.buttons["儲存規則"].firstMatch
    save.tap()
    XCTAssertTrue(app.alerts["套用永久清理規則？"].waitForExistence(timeout: 5))
    app.alerts.buttons["取消"].tap()
    control.tap()
    XCTAssertFalse(save.isEnabled)
  }
}
