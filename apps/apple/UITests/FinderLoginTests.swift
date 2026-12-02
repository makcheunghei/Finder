import XCTest

@MainActor final class FinderLoginTests: XCTestCase {
  private func required(_ name: String) throws -> String {
    guard let value = ProcessInfo.processInfo.environment[name] else {
      throw XCTSkip("Supply a disposable Finder login fixture.")
    }
    return value
  }

  private func field(_ app: XCUIApplication, _ id: String) -> XCUIElement {
    app.descendants(matching: .any).matching(identifier: id).firstMatch
  }

  private func replace(_ input: XCUIElement, with value: String) {
    input.tap()
    input.typeKey("a", modifierFlags: .command)
    input.typeText(value)
  }

  private func dismissPasswordPrompt(_ app: XCUIApplication) {
    for surface in [XCUIApplication(bundleIdentifier: "com.apple.springboard"), app] {
      let later = surface.buttons.matching(
        NSPredicate(
          format: "label IN %@",
          ["稍後決定", "稍後再說", "Not Now", "Never for This App"])
      ).firstMatch
      if later.exists && later.isHittable {
        later.tap()
        return
      }
    }
  }

  private func openAccount(_ app: XCUIApplication) {
    XCTAssertTrue(field(app, "source-Files").waitForExistence(timeout: 12))
    dismissPasswordPrompt(app)
    if app.buttons["暫時不用"].exists { app.buttons["暫時不用"].tap() }
    field(app, "accountMenu").tap()
    app.buttons["帳號"].tap()
    let signOut = field(app, "logoutCurrent")
    if !signOut.isHittable { app.swipeUp() }
    XCTAssertTrue(signOut.waitForExistence(timeout: 5))
  }

  func testRememberLoginAndIsolateServerAndAccount() throws {
    let server = try required("FINDER_LOGIN_URL")
    let user = try required("FINDER_LOGIN_USER")
    let password = try required("FINDER_LOGIN_PASSWORD")
    continueAfterFailure = false
    let app = XCUIApplication()
    app.launchArguments = ["-server", server]
    app.launch()
    let checkbox = field(app, "rememberLogin")
    let username = field(app, "loginUsername")
    let submit = app.buttons["登入 Finder"]
    XCTAssertTrue(checkbox.waitForExistence(timeout: 8))
    XCTAssertEqual(checkbox.value as? String, "0")
    checkbox.tap()
    username.tap()
    username.typeText(user)
    field(app, "loginPassword").tap()
    field(app, "loginPassword").typeText(password)
    XCTAssertEqual(checkbox.value as? String, "1")
    submit.tap()
    XCTAssertTrue(field(app, "source-Files").waitForExistence(timeout: 12))
    dismissPasswordPrompt(app)
    app.terminate()
    app.launch()
    openAccount(app)
    XCTAssertTrue(app.staticTexts["登入到期"].exists)
    field(app, "logoutCurrent").tap()

    XCTAssertTrue(checkbox.waitForExistence(timeout: 8))
    XCTAssertEqual(username.value as? String, user)
    XCTAssertEqual(checkbox.value as? String, "1")
    XCTAssertTrue(submit.isEnabled)
    replace(username, with: user + "-other")
    XCTAssertEqual(checkbox.value as? String, "0")
    XCTAssertFalse(submit.isEnabled)
    replace(username, with: user)
    XCTAssertTrue(submit.isEnabled)

    let origin = field(app, "loginServer")
    replace(origin, with: server + "other/")
    XCTAssertEqual(checkbox.value as? String, "0")
    XCTAssertFalse(submit.isEnabled)
    replace(origin, with: server)
    XCTAssertEqual(username.value as? String, user)
    XCTAssertEqual(checkbox.value as? String, "1")
    submit.tap()  // A successful real login proves the saved password was filled.
    openAccount(app)
    field(app, "logoutCurrent").tap()
    XCTAssertTrue(checkbox.waitForExistence(timeout: 8))
    checkbox.tap()
    app.terminate()
    app.launch()
    XCTAssertTrue(checkbox.waitForExistence(timeout: 8))
    XCTAssertEqual(checkbox.value as? String, "0")
    XCTAssertFalse(submit.isEnabled)
    XCTAssertNotEqual(username.value as? String, user)

    username.tap()
    username.typeText(user)
    field(app, "loginPassword").tap()
    field(app, "loginPassword").typeText(password)
    submit.tap()
    XCTAssertTrue(field(app, "source-Files").waitForExistence(timeout: 12))
    dismissPasswordPrompt(app)
    app.terminate()
    app.launch()
    openAccount(app)
    field(app, "logoutCurrent").tap()
    XCTAssertTrue(checkbox.waitForExistence(timeout: 8))
    XCTAssertEqual(checkbox.value as? String, "0")
    XCTAssertFalse(submit.isEnabled)
    XCTAssertNotEqual(username.value as? String, user)
  }

  func testExpiryRequiresNewLoginAndOTP() async throws {
    let server = try required("FINDER_EXPIRY_URL")
    let user = try required("FINDER_LOGIN_USER")
    let password = try required("FINDER_LOGIN_PASSWORD")
    let otp = try required("FINDER_FIXTURE_OTP")
    func events() async throws -> [String: Int] {
      let endpoint = try XCTUnwrap(URL(string: server)?.appending(path: "test/events"))
      let (data, _) = try await URLSession.shared.data(from: endpoint)
      return try JSONDecoder().decode([String: Int].self, from: data)
    }
    let before = try await events()
    continueAfterFailure = false
    let app = XCUIApplication()
    app.launchArguments = ["-server", server]
    app.launch()
    let checkbox = field(app, "rememberLogin")
    let username = field(app, "loginUsername")
    let passwordField = field(app, "loginPassword")
    let code = app.textFields["一次性驗證碼（如適用）"]
    let submit = app.buttons["登入 Finder"]
    XCTAssertTrue(checkbox.waitForExistence(timeout: 8))
    username.tap()
    username.typeText(user)
    passwordField.tap()
    passwordField.typeText(password)
    code.tap()
    code.typeText(otp)
    checkbox.tap()
    submit.tap()
    XCTAssertTrue(field(app, "source-Files").waitForExistence(timeout: 10))
    dismissPasswordPrompt(app)
    XCTAssertTrue(app.staticTexts["登入已到期，請重新登入。"].waitForExistence(timeout: 32))
    XCTAssertEqual(username.value as? String, user)
    XCTAssertEqual(checkbox.value as? String, "1")
    XCTAssertTrue(submit.isEnabled)
    submit.tap()
    XCTAssertTrue(app.staticTexts["需要一次性驗證碼。"].waitForExistence(timeout: 6))
    code.tap()
    code.typeText(otp)
    submit.tap()
    XCTAssertTrue(field(app, "source-Files").waitForExistence(timeout: 10))
    app.terminate()
    try await Task.sleep(for: .seconds(17))
    app.launch()
    XCTAssertTrue(app.staticTexts["登入已到期，請重新登入。"].waitForExistence(timeout: 8))
    XCTAssertEqual(checkbox.value as? String, "1")
    XCTAssertTrue(submit.isEnabled)
    checkbox.tap()
    let after = try await events()
    XCTAssertEqual((after["successful"] ?? 0) - (before["successful"] ?? 0), 2)
    XCTAssertEqual((after["signin_requests"] ?? 0) - (before["signin_requests"] ?? 0), 3)
    XCTAssertEqual(after["renewals"], before["renewals"])
  }
}
