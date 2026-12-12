import XCTest

@MainActor final class NativeMCPTests: XCTestCase {
  func testNativeCredentialManagementAndAccountIsolation() throws {
    let environment = ProcessInfo.processInfo.environment
    guard let server = environment["FINDER_NATIVE_MCP_URL"],
      let owner = environment["FINDER_NATIVE_MCP_OWNER"],
      let other = environment["FINDER_NATIVE_MCP_OTHER"],
      let password = environment["FINDER_NATIVE_MCP_PASSWORD"],
      let grantName = environment["FINDER_NATIVE_MCP_GRANT"]
    else { throw XCTSkip("Requires two ordinary accounts and a Web-approved OAuth grant.") }
    continueAfterFailure = false

    let app = XCUIApplication()
    let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
    app.launchArguments = ["-server", server]
    app.launch()
    let tokenName = "Native MCP " + String(UUID().uuidString.prefix(8))

    func element(_ id: String) -> XCUIElement {
      app.descendants(matching: .any).matching(identifier: id).firstMatch
    }

    func tap(_ target: XCUIElement, scroll: Bool = true) {
      if scroll && (!target.waitForExistence(timeout: 2) || !target.isHittable) {
        let list = app.collectionViews.allElementsBoundByIndex.first(where: \.isHittable)
        for _ in 0..<4 where !target.isHittable {
          if let list { list.swipeUp() } else { app.swipeUp() }
        }
      }
      XCTAssertTrue(target.waitForExistence(timeout: 6), "Missing \(target.identifier)")
      if !target.isHittable {
        let screenshot = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
        screenshot.lifetime = .keepAlways
        add(screenshot)
        XCTFail("Cannot tap \(target.identifier)")
        return
      }
      target.tap()
    }

    func dismissPasswordPrompt() {
      let labels = ["稍後決定", "稍後再說", "Not Now", "Never for This App"]
      for surface in [springboard, app] {
        let later = surface.buttons.matching(NSPredicate(format: "label IN %@", labels)).firstMatch
        if later.exists && later.isHittable {
          later.tap()
          return
        }
      }
    }

    func login(_ username: String) {
      let name = app.textFields["loginUsername"]
      tap(name)
      name.typeText(username)
      let secret = app.secureTextFields["loginPassword"]
      secret.tap()
      secret.typeText(password)
      app.buttons["登入 Finder"].tap()
      XCTAssertTrue(element("accountMenu").waitForExistence(timeout: 12))
      dismissPasswordPrompt()
      let later = app.buttons["暫時不用"]
      if later.exists && later.isHittable { later.tap() }
    }

    func openAccounts(_ username: String) {
      let menu = element("accountMenu")
      XCTAssertTrue(menu.waitForExistence(timeout: 12))
      XCTAssertEqual(menu.value as? String, username)
      dismissPasswordPrompt()
      tap(menu, scroll: false)
      tap(app.buttons["帳號"])
    }

    func openMCP(_ username: String) {
      openAccounts(username)
      tap(element("nativeMCPManagement"))
      let account = element("nativeMCPExpectedAccount")
      XCTAssertTrue(account.waitForExistence(timeout: 7))
      XCTAssertTrue((account.label + (account.value as? String ?? "")).contains(username))
    }

    func backToAccounts() {
      let bar = app.navigationBars["MCP 連接"]
      tap(bar.buttons.firstMatch, scroll: false)
    }

    func showOAuth() {
      tap(app.segmentedControls.buttons["OAuth 授權"])
    }

    func revoke(_ name: String) {
      tap(app.buttons["撤銷 " + name])
      tap(app.alerts.buttons.matching(identifier: "撤銷").firstMatch, scroll: false)
    }

    if app.textFields["loginUsername"].waitForExistence(timeout: 4) { login(owner) }
    openMCP(owner)
    tap(app.buttons["nativeMCPCreateToken"])
    let name = app.textFields["nativeMCPTokenName"]
    tap(name)
    name.typeText(tokenName)
    let download = app.switches["finder:download"]
    if !download.isHittable { app.swipeUp() }
    XCTAssertTrue(download.waitForExistence(timeout: 7))
    download.coordinate(withNormalizedOffset: CGVector(dx: 0.93, dy: 0.5)).tap()
    XCTAssertEqual(download.value as? String, "1")
    tap(app.buttons["nativeMCPSubmitToken"], scroll: false)
    tap(app.alerts.buttons.matching(identifier: "建立").firstMatch, scroll: false)
    let oneTimeSecret = app.staticTexts["nativeMCPOneTimeToken"]
    XCTAssertTrue(oneTimeSecret.waitForExistence(timeout: 8))
    XCTAssertTrue(oneTimeSecret.label.hasPrefix("fmpat_"))
    tap(app.buttons["複製 Token"])
    XCTAssertTrue(app.buttons["已複製"].exists)
    tap(app.buttons["nativeMCPTokenClose"], scroll: false)
    XCTAssertTrue(app.staticTexts[tokenName].waitForExistence(timeout: 7))
    XCTAssertTrue(app.staticTexts["讀取、簽發下載連結"].exists)
    XCTAssertFalse(oneTimeSecret.exists)
    showOAuth()
    XCTAssertTrue(app.staticTexts[grantName].waitForExistence(timeout: 7))
    backToAccounts()

    tap(app.buttons["addNativeAccount"])
    login(other)
    openMCP(other)
    XCTAssertTrue(app.staticTexts["未有個人 Token"].waitForExistence(timeout: 7))
    XCTAssertFalse(app.staticTexts[tokenName].exists)
    showOAuth()
    XCTAssertTrue(app.staticTexts["未有 OAuth 授權"].waitForExistence(timeout: 7))
    XCTAssertFalse(app.staticTexts[grantName].exists)
    backToAccounts()
    tap(element("switch-" + owner))

    openMCP(owner)
    revoke(tokenName)
    XCTAssertTrue(app.staticTexts["未有個人 Token"].waitForExistence(timeout: 7))
    showOAuth()
    revoke(grantName)
    XCTAssertTrue(app.staticTexts["未有 OAuth 授權"].waitForExistence(timeout: 7))
  }
}
