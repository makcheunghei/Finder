import XCTest

@MainActor final class NativeAccountsTests: XCTestCase {
  func testDeclineEnableCancelFallbackAndSwitchAccounts() throws {
    let environment = ProcessInfo.processInfo.environment
    guard let server = environment["FINDER_LOGIN_URL"],
      let writer = environment["FINDER_LOGIN_USER"],
      let password = environment["FINDER_LOGIN_PASSWORD"],
      let reader = environment["FINDER_SECOND_USER"],
      let readerPassword = environment["FINDER_SECOND_PASSWORD"]
    else { throw XCTSkip("Requires two disposable Finder accounts and an enrolled simulator.") }
    continueAfterFailure = false
    let app = XCUIApplication()
    let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
    app.launchArguments = ["-server", server]
    app.launch()

    func element(_ id: String) -> XCUIElement {
      app.descendants(matching: .any).matching(identifier: id).firstMatch
    }
    func tap(_ id: String) {
      let target = element(id)
      if !target.waitForExistence(timeout: 2) || !target.isHittable {
        let list = app.collectionViews.firstMatch
        for _ in 0..<3 {
          if target.exists && target.isHittable { break }
          if list.exists { list.swipeUp() } else { app.swipeUp() }
        }
      }
      XCTAssertTrue(target.waitForExistence(timeout: 6), "Missing " + id)
      target.tap()
    }
    func passwordLogin(_ username: String, _ secret: String) {
      let user = element("loginUsername")
      XCTAssertTrue(user.waitForExistence(timeout: 8))
      if user.isEnabled && user.value as? String != username {
        user.tap()
        if let value = user.value as? String, !value.isEmpty, value != "用戶名稱" {
          user.typeKey("a", modifierFlags: .command)
        }
        user.typeText(username)
      }
      let input = element("loginPassword")
      input.tap()
      if let value = input.value as? String, value.contains("•") {
        input.typeKey("a", modifierFlags: .command)
      }
      input.typeText(secret)
      app.buttons["登入 Finder"].tap()
    }
    func dismissSystemPrompt() {
      for surface in [springboard, app] {
        let later = surface.buttons.matching(
          NSPredicate(
            format: "label IN %@",
            ["稍後決定", "稍後再說", "Not Now", "Never for This App"])
        ).firstMatch
        if later.exists && later.isHittable { later.tap() }
      }
    }
    func accountMenu(_ username: String) {
      dismissSystemPrompt()
      let menu = element("accountMenu")
      XCTAssertTrue(menu.waitForExistence(timeout: 10))
      XCTAssertEqual(menu.value as? String, username)
      menu.tap()
      app.buttons["帳號"].tap()
      XCTAssertTrue(element("logoutCurrent").waitForExistence(timeout: 5))
    }

    func cancelBiometrics() {
      // A failed match presents the system's retry/cancel dialog. Backgrounding also
      // interrupts evaluations on simulators that only show the compact Face ID glyph.
      for event in [
        "com.apple.BiometricKit_Sim.pearl.nomatch",
        "com.apple.BiometricKit_Sim.fingerTouch.nomatch",
      ] {
        CFNotificationCenterPostNotification(
          CFNotificationCenterGetDarwinNotifyCenter(), CFNotificationName(event as CFString), nil,
          nil, true)
      }
      let predicate = NSPredicate(format: "label IN %@", ["取消", "Cancel"])
      for surface in [springboard, app] {
        let cancel = surface.buttons.matching(predicate).firstMatch
        if cancel.waitForExistence(timeout: 2), cancel.isHittable {
          cancel.tap()
          return
        }
      }
      XCUIDevice.shared.press(.home)
      app.activate()
    }

    XCTAssertFalse(app.staticTexts["使用 Google 登入"].exists)
    XCTAssertFalse(app.staticTexts["使用 Apple 登入"].exists)
    passwordLogin(writer, password)
    let decline = app.buttons["暫時不用"]
    XCTAssertTrue(decline.waitForExistence(timeout: 8))
    decline.tap()
    accountMenu(writer)
    tap("enableBiometric")
    // Consent belongs to SpringBoard on Face ID simulators.
    let allow = springboard.buttons.matching(
      NSPredicate(format: "label IN %@", ["Allow", "允許", "好", "OK"])
    ).firstMatch
    if allow.waitForExistence(timeout: 2) { allow.tap() }
    for _ in 0..<12 {
      if element("disableBiometric").exists { break }
      for event in [
        "com.apple.BiometricKit_Sim.pearl.match", "com.apple.BiometricKit_Sim.fingerTouch.match",
      ] {
        CFNotificationCenterPostNotification(
          CFNotificationCenterGetDarwinNotifyCenter(), CFNotificationName(event as CFString), nil,
          nil, true)
      }
      RunLoop.current.run(until: Date().addingTimeInterval(0.35))
    }
    XCTAssertTrue(element("disableBiometric").waitForExistence(timeout: 5))
    func displayedExpiry() -> String {
      let row = element("nativeSessionExpiry")
      return row.label + (row.value as? String ?? "")
    }
    let oldExpiry = displayedExpiry()
    tap("renewBiometric")
    cancelBiometrics()
    XCTAssertTrue(element("renewBiometric").isEnabled)
    XCTAssertEqual(displayedExpiry(), oldExpiry)
    XCTAssertTrue(element("logoutCurrent").exists)
    app.terminate()
    app.launch()
    accountMenu(writer)
    XCTAssertEqual(displayedExpiry(), oldExpiry)
    tap("addNativeAccount")
    passwordLogin(reader, readerPassword)
    XCTAssertTrue(decline.waitForExistence(timeout: 8))
    decline.tap()
    accountMenu(reader)
    tap("switch-" + writer)
    accountMenu(writer)
    tap("logoutCurrent")
    tap("biometricLogin")
    cancelBiometrics()
    XCTAssertTrue(element("loginPassword").isEnabled)
    XCTAssertFalse(element("accountMenu").exists)
    passwordLogin(writer, password)
    accountMenu(writer)
    tap("disableBiometric")
    XCTAssertTrue(element("enableBiometric").waitForExistence(timeout: 8))
    tap("switch-" + reader)
    accountMenu(reader)
    tap("logoutCurrent")
    XCTAssertTrue(element("loginAccounts").waitForExistence(timeout: 8))
  }
}

extension NativeAccountsTests {
  func testForegroundScopeRemovalClosesPreview() async throws {
    try await checkScopeRemoval(inBackground: true)
  }

  func testPeriodicScopeRemovalClosesPreview() async throws {
    try await checkScopeRemoval(inBackground: false)
  }

  private func checkScopeRemoval(inBackground: Bool) async throws {
    let env = ProcessInfo.processInfo.environment
    guard let server = env["FINDER_LOGIN_URL"], let username = env["FINDER_SECOND_USER"],
      let password = env["FINDER_SECOND_PASSWORD"], let endpoint = env["FINDER_SCOPE_CONTROL"],
      let control = URL(string: endpoint)
    else { throw XCTSkip("Requires a disposable scoped reader and a loopback scope controller.") }
    continueAfterFailure = false
    let app = XCUIApplication()
    app.launchArguments = ["-server", server, "-account", username]
    app.launch()
    func ui(_ id: String) -> XCUIElement {
      app.descendants(matching: .any).matching(identifier: id).firstMatch
    }
    if ui("loginPassword").waitForExistence(timeout: 2) {
      ui("loginPassword").tap()
      ui("loginPassword").typeText(password)
      app.buttons["登入 Finder"].tap()
      XCTAssertTrue(ui("source-Files").waitForExistence(timeout: 12))
    }
    // Scope inspection uses an existing verified session, outside the stacked
    // AutoFill and first-enrollment sheets from password sign-in.
    app.terminate()
    app.launch()
    let source = ui("source-Files")
    XCTAssertTrue(source.waitForExistence(timeout: 10))
    source.tap()
    let document = ui("entry-visible.txt")
    XCTAssertTrue(document.waitForExistence(timeout: 8))
    if UIDevice.current.userInterfaceIdiom == .pad { document.doubleTap() } else { document.tap() }
    let preview = ui("previewText")
    XCTAssertTrue(preview.waitForExistence(timeout: 10))
    let original = preview.label
    XCUIDevice.shared.press(.home)
    app.activate()
    XCTAssertTrue(preview.waitForExistence(timeout: 8))
    XCTAssertEqual(preview.label, original)
    if inBackground { XCUIDevice.shared.press(.home) }
    func change(_ action: String) async throws {
      var req = URLRequest(url: control.appending(path: action))
      req.httpMethod = "POST"
      let (_, response) = try await URLSession.shared.data(for: req)
      XCTAssertEqual((response as? HTTPURLResponse)?.statusCode, 204)
    }
    try await change("drop")
    if inBackground { app.activate() }
    let gone = NSPredicate(format: "exists == false")
    let wait = XCTNSPredicateExpectation(predicate: gone, object: preview)
    let status = await XCTWaiter.fulfillment(of: [wait], timeout: inBackground ? 10 : 75)
    try await change("restore")
    XCTAssertEqual(status, .completed)
    XCTAssertFalse(ui("entry-visible.txt").exists)
    XCTAssertFalse(ui("dockPreview-visible.txt").exists)
    XCTAssertFalse(ui("source-Files").exists)
    XCTAssertTrue(ui("accountMenu").exists || ui("loginPassword").exists)
  }
}

extension NativeAccountsTests {
  func testAcceptFirstOfferAndRenewVisibleDeadline() throws {
    let env = ProcessInfo.processInfo.environment
    guard let server = env["FINDER_LOGIN_URL"], let username = env["FINDER_LOGIN_USER"],
      let password = env["FINDER_LOGIN_PASSWORD"]
    else {
      throw XCTSkip("Requires a fresh disposable account installation and an enrolled simulator.")
    }
    continueAfterFailure = false
    let app = XCUIApplication()
    app.launchArguments = ["-server", server]
    app.launch()
    func ui(_ id: String) -> XCUIElement {
      app.descendants(matching: .any).matching(identifier: id).firstMatch
    }
    let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
    func match() {
      for event in [
        "com.apple.BiometricKit_Sim.pearl.match", "com.apple.BiometricKit_Sim.fingerTouch.match",
      ] {
        CFNotificationCenterPostNotification(
          CFNotificationCenterGetDarwinNotifyCenter(), CFNotificationName(event as CFString), nil,
          nil, true)
      }
    }
    XCTAssertTrue(ui("loginPassword").waitForExistence(timeout: 8))
    ui("loginUsername").tap()
    ui("loginUsername").typeText(username)
    ui("loginPassword").tap()
    ui("loginPassword").typeText(password)
    app.buttons["登入 Finder"].tap()
    let offer = app.buttons["啟用"].firstMatch
    XCTAssertTrue(offer.waitForExistence(timeout: 8))
    for surface in [springboard, app] {
      let later = surface.buttons.matching(
        NSPredicate(format: "label IN %@", ["稍後決定", "稍後再說", "Not Now"])
      ).firstMatch
      if later.exists && later.isHittable { later.tap() }
    }
    let monitor = addUIInterruptionMonitor(withDescription: "Consent for this scoped QA account") {
      alert in
      for label in ["稍後決定", "稍後再說", "Not Now", "啟用", "允許", "Allow", "好", "OK"] {
        let button = alert.buttons[label]
        if button.exists {
          button.tap()
          return true
        }
      }
      return false
    }
    defer { removeUIInterruptionMonitor(monitor) }
    // AutoFill may present its save-password sheet over the app's offer. Wait
    // for the app's offer itself to disappear before targeting the underlying menu.
    for _ in 0..<5 {
      guard offer.exists else { break }
      for surface in [springboard, app] {
        let later = surface.buttons.matching(
          NSPredicate(format: "label IN %@", ["稍後決定", "稍後再說", "Not Now"])
        ).firstMatch
        if later.exists && later.isHittable { later.tap() }
      }
      if offer.exists { offer.tap() }
      RunLoop.current.run(until: Date().addingTimeInterval(0.5))
    }
    XCTAssertFalse(offer.exists, "The enrollment offer must receive the affirmative tap")
    let allow = springboard.buttons.matching(
      NSPredicate(format: "label IN %@", ["好", "OK", "允許", "Allow"])
    ).firstMatch
    if allow.waitForExistence(timeout: 2), allow.isHittable { allow.tap() }
    for _ in 0..<8 {
      match()
      RunLoop.current.run(until: Date().addingTimeInterval(0.3))
    }
    ui("accountMenu").tap()
    app.buttons["帳號"].tap()
    XCTAssertTrue(ui("renewBiometric").waitForExistence(timeout: 8))
    let expiry = ui("nativeSessionExpiry")
    let previous = expiry.label + (expiry.value as? String ?? "")
    ui("renewBiometric").tap()
    for _ in 0..<12 {
      match()
      if app.staticTexts["已更新登入時段"].exists { break }
      RunLoop.current.run(until: Date().addingTimeInterval(0.3))
    }
    XCTAssertTrue(app.staticTexts["已更新登入時段"].waitForExistence(timeout: 8))
    XCTAssertNotEqual(expiry.label + (expiry.value as? String ?? ""), previous)
    ui("disableBiometric").tap()
    XCTAssertTrue(ui("enableBiometric").waitForExistence(timeout: 8))
    ui("logoutCurrent").tap()
    XCTAssertTrue(ui("loginPassword").waitForExistence(timeout: 8))
  }
}
