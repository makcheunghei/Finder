import UIKit
import XCTest

@MainActor final class FinderDesignTests: XCTestCase {
  private func find(_ id: String, _ app: XCUIApplication) -> XCUIElement {
    app.descendants(matching: .any).matching(identifier: id).firstMatch
  }
  private func shot(_ name: String, _ app: XCUIApplication) {
    let a = XCTAttachment(screenshot: XCUIScreen.main.screenshot())
    a.name = name
    a.lifetime = .keepAlways
    add(a)
  }
  private func login(_ readOnly: Bool = false) throws -> XCUIApplication {
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_DESIGN_FIXTURE"] == "1", let server = env["FINDER_TEST_URL"],
      let user = env[readOnly ? "FINDER_READER_USER" : "FINDER_TEST_USER"],
      let pass = env[readOnly ? "FINDER_READER_PASSWORD" : "FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Supply the two scoped Finder design fixtures.") }
    return login(server: server, user: user, password: pass)
  }
  private func login(server: String, user: String, password: String) -> XCUIApplication {
    continueAfterFailure = false
    let app = XCUIApplication()
    app.launchArguments = ["-server", server, "-account", user]
    app.launch()
    let source = find("source-Files", app)
    if !source.waitForExistence(timeout: 2) {
      let field = app.secureTextFields["密碼"]
      XCTAssertTrue(field.waitForExistence(timeout: 10))
      field.tap()
      field.typeText(password)
      app.buttons["登入 Finder"].tap()
    }
    XCTAssertTrue(source.waitForExistence(timeout: 15))
    let system = XCUIApplication(bundleIdentifier: "com.apple.springboard")
    for surface in [system, app] {
      let later = surface.buttons.matching(
        NSPredicate(format: "label IN %@", ["稍後決定", "Not Now", "Never for This App"])
      ).firstMatch
      if later.exists && later.isHittable {
        later.tap()
        break
      }
    }
    return app
  }
  private func menu(_ app: XCUIApplication) {
    let b = find("createMenu", app)
    XCTAssertTrue(b.waitForExistence(timeout: 6))
    b.tap()
  }
  private func wait(
    _ element: XCUIElement, _ timeout: TimeInterval = 8, file: StaticString = #filePath,
    line: UInt = #line
  ) { XCTAssertTrue(element.waitForExistence(timeout: timeout), file: file, line: line) }
  private func showJobHistory(_ app: XCUIApplication) {
    let history = find("transfer-history", app)
    wait(history, 20)
    if history.label == "顯示工作紀錄" { history.tap() }
  }
  private func revealJobAction(_ action: XCUIElement, in row: XCUIElement, app: XCUIApplication) {
    wait(row, 20)
    if !action.exists {
      let details = row.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "details-")).firstMatch
      if details.exists { details.tap() }
    }
    wait(action, 20)
    for _ in 0..<3 where !action.isHittable {
      let scroll = find("transfer-panel", app).scrollViews.firstMatch
      if !scroll.isHittable { break }
      scroll.swipeUp()
    }
  }
  func testCopyProgressControls() async throws {
    let env = ProcessInfo.processInfo.environment
    guard let root = env["FINDER_COPY_DIR"], root.hasPrefix("/copy-qa-"),
      let server = env["FINDER_COPY_CONTROL_URL"] ?? env["FINDER_TEST_URL"],
      let base = URL(string: server), ["127.0.0.1", "localhost"].contains(base.host),
      let user = env["FINDER_COPY_CONTROL_USER"] ?? env["FINDER_TEST_USER"],
      let password = env["FINDER_COPY_CONTROL_PASSWORD"] ?? env["FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Supply two disposable copy sources and FINDER_COPY_DIR.") }
    let service = JobTestService(base: base, password: password)
    let isPad = UIDevice.current.userInterfaceIdiom == .pad
    XCUIDevice.shared.orientation = isPad ? .landscapeLeft : .portrait
    let app = login(server: server, user: user, password: password)
    find("source-Files", app).tap()
    _ = try await service.api("auth/login", "POST", query: ["username": user], login: true)
    let dir = root + "/app-" + UUID().uuidString
    for path in [dir, dir + "/SSD"] {
      try await service.seed("Archive", path: path)
    }
    let items = ["note.txt", "大型測試.dat"].map {
      [
        "fromSource": "Files", "fromPath": root + "/" + $0, "toSource": "Archive",
        "toPath": dir + "/SSD/" + $0,
      ]
    }
    let data = try await service.api(
      "finder/jobs", "POST", body: ["kind": "copy", "requestId": UUID().uuidString, "items": items])
    let job = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    let id = try XCTUnwrap(job["id"] as? String)
    let row = find("copyRow-" + id, app)
    let button = find("copyProgressButton", app)
    button.tap()
    let pause = row.buttons["pause-" + id]
    let pausing = NSPredicate(format: "label == %@", "暫停複製")
    let resuming = NSPredicate(format: "label == %@", "繼續複製")
    XCTAssertTrue(awaitConfirmation(pausing, on: pause))
    let progress = row.staticTexts["copyBytes"]
    let rate = row.staticTexts["rate-" + id]
    let numericRate = NSPredicate(
      format: "label MATCHES %@", #"傳輸速度 (?:[0-9]+|[0-9]{1,3}(?:,[0-9]{3})+)\.[0-9] MB/s"#)
    XCTAssertTrue(awaitConfirmation(numericRate, on: rate))
    if let fixtureRate = env["FINDER_COPY_CONTROL_RATE"] {
      XCTAssertEqual(rate.label, "傳輸速度 " + fixtureRate)
    }
    XCTAssertTrue(awaitConfirmation(NSPredicate(format: "label CONTAINS %@", "約"), on: progress))
    let visualDeadline = Date().addingTimeInterval(35)
    while Date() < visualDeadline {
      let values =
        try JSONSerialization.jsonObject(with: await service.api("finder/jobs"))
        as? [[String: Any]]
      if let current = values?.first(where: { $0["id"] as? String == id }),
        let copied = current["copied"] as? Double, let total = current["total"] as? Double,
        total > 0, copied / total >= 0.21
      {
        break
      }
      try await Task.sleep(for: .milliseconds(150))
    }
    shot(isPad ? "ipad-copy-progress" : "phone-copy-progress", app)
    let hide = find(isPad ? "transfer-close" : "hideCopyProgress", app)
    hide.tap()
    XCTAssertTrue(row.waitForNonExistence(timeout: 5))
    button.tap()
    wait(pause)
    pause.tap()
    XCTAssertTrue(awaitConfirmation(resuming, on: pause))
    XCTAssertFalse(rate.exists)
    let checkpoint = progress.label
    XCTAssertTrue(checkpoint.contains("已暫停"), checkpoint)
    hide.tap()
    app.terminate()
    app.launch()
    find("copyProgressButton", app).tap()
    XCTAssertTrue(awaitConfirmation(resuming, on: pause))
    XCTAssertEqual(progress.label, checkpoint)
    let conflict = dir + "/SSD/大型測試.dat"
    let replacement = "Synthetic destination that started during pause"
    try await service.seed("Archive", path: conflict, text: replacement)
    pause.tap()
    let retry = row.buttons["從已保存位置繼續"]
    let keepBoth = row.buttons["collision-keepBoth"]
    XCTAssertTrue(awaitConfirmation(
      NSPredicate { _, _ in retry.exists || keepBoth.exists }, on: row))
    let retained = try await service.api("resources/download", query: ["source": "Archive", "file": conflict])
    XCTAssertEqual(String(decoding: retained, as: UTF8.self), replacement)
    let resumable = retry.exists
    if resumable {
      wait(row.staticTexts.containing(NSPredicate(format: "label CONTAINS %@", "同名")).firstMatch)
      shot(isPad ? "ipad-copy-retry" : "phone-copy-retry", app)
      _ = try await service.api(
        "finder/jobs", "POST",
        body: ["kind": "trash", "requestId": UUID().uuidString,
               "items": [["fromSource": "Archive", "fromPath": conflict]]])
      retry.tap()
      XCTAssertTrue(awaitConfirmation(pausing, on: pause))
    } else {
      shot(isPad ? "ipad-copy-conflict" : "phone-copy-conflict", app)
    }
    let cancel = row.buttons["取消複製"]
    revealJobAction(cancel, in: row, app: app)
    cancel.tap()
    let confirm = app.buttons["確定取消"].firstMatch
    wait(confirm)
    confirm.tap()
    showJobHistory(app)
    let clear = row.buttons["清除此工作紀錄"]
    revealJobAction(clear, in: row, app: app)
    XCTAssertTrue(progress.label.contains("已取消"))
    if !resumable {
      let retained = try await service.api("resources/download", query: ["source": "Archive", "file": conflict])
      XCTAssertEqual(String(decoding: retained, as: UTF8.self), replacement)
    }
    clear.tap()
    XCTAssertTrue(row.waitForNonExistence(timeout: 6))
    _ = try await service.api("auth/logout", "POST")
  }
  func testTransferPriorities() async throws {
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_TRANSFER_ACCEPTANCE"] == "1",
      let base = env["FINDER_TEST_URL"].flatMap(URL.init(string:)), base.host == "127.0.0.1",
      let user = env["FINDER_TEST_USER"], let pass = env["FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Supply the isolated two-pool transfer fixture.") }
    let pad = UIDevice.current.userInterfaceIdiom == .pad
    XCUIDevice.shared.orientation = pad ? .landscapeLeft : .portrait
    let api = JobTestService(base: base, password: pass)
    _ = try await api.api("auth/login", "POST", query: ["username": user], login: true)
    let suffix = UUID().uuidString.prefix(8)
    let name = "A-scope-\(suffix)"
    let scope = "/" + name
    for source in ["Files", "Archive"] {
      try await api.seed(source, path: scope)
      try await api.seed(source, path: scope + "/both.txt", text: source)
    }
    let term = "find-\(suffix)"
    if pad {
      try await api.seed("Files", path: scope + scope)
      try await api.seed(
        "Files", path: scope + scope + "/" + term + "-in.txt", text: "nested scope preview")
      try await api.seed("Files", path: "/" + term + "-out.txt", text: "outside the search scope")
    }
    let app = try login()
    app.terminate()
    app.launch()
    let root = find("source-Files", app)
    wait(root, 15)
    root.tap()
    if pad {
      let corpusName = "1000-紀錄.txt"
      app.buttons["搜尋"].tap()
      let field = app.textFields["搜尋此資料夾"]
      wait(field)
      field.tap()
      field.typeText("1000-")
      let corpus = find("entry-" + corpusName, app)
      wait(corpus, 25)
      corpus.doubleTap()
      wait(find("previewText", app), 15)
      find("closePreviewWindow", app).tap()
      app.buttons["完成"].firstMatch.tap()
      let parent = find("entry-" + name, app)
      wait(parent)
      parent.doubleTap()
      app.buttons["搜尋"].tap()
      wait(field)
      field.tap()
      field.typeText(term)
      let inside = find("entry-" + term + "-in.txt", app)
      wait(inside, 20)
      XCTAssertFalse(find("entry-" + term + "-out.txt", app).exists)
      shot("ipad-recursive-search", app)
      inside.doubleTap()
      let preview = find("previewText", app)
      wait(preview)
      XCTAssertTrue(preview.label.contains("nested scope preview"))
      find("closePreviewWindow", app).tap()
      app.buttons["完成"].firstMatch.tap()
    }
    let data = try await api.api(
      "finder/jobs", "POST",
      body: [
        "kind": "copy",
        "requestId": UUID().uuidString,
        "items": [
          [
            "fromSource": "Files", "fromPath": scope,
            "toSource": "Archive", "toPath": scope,
          ]
        ],
      ])
    let job = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    let row = find("copyRow-" + (try XCTUnwrap(job["id"] as? String)), app)
    find("copyProgressButton", app).tap()
    let merge = row.buttons["collision-merge"]
    wait(merge, 15)
    shot(pad ? "ipad-merge" : "iphone-merge", app)
    merge.tap()
    let keep = row.buttons["collision-keepBoth"]
    let fileReplace = row.buttons.matching(
      NSPredicate(format: "identifier == %@ AND label == %@", "collision-replace", "取代檔案")
    ).firstMatch
    wait(fileReplace, 15)
    keep.tap()
    showJobHistory(app)
    revealJobAction(row.buttons["清除此工作紀錄"], in: row, app: app)
    for (file, expected) in [("both.txt", "Archive"), ("both 2.txt", "Files")] {
      let contents = try await api.api(
        "resources/download", query: ["source": "Archive", "file": scope + "/" + file])
      XCTAssertEqual(String(decoding: contents, as: UTF8.self), expected)
    }
  }
  func testSharedFolderStress() async throws {
    let env = ProcessInfo.processInfo.environment
    guard let base = env["FINDER_STRESS_HUB"].flatMap(URL.init(string:)),
      base.host == "127.0.0.1", env["FINDER_DESIGN_FIXTURE"] == "1"
    else { throw XCTSkip("Supply the local, coordinated folder stress fixture.") }
    let pad = UIDevice.current.userInterfaceIdiom == .pad
    let peer = base.appendingPathComponent(pad ? "ipad" : "iphone")
    XCUIDevice.shared.orientation = pad ? .landscapeLeft : .portrait
    let app = try login()
    func dismissSavePassword() {
      let labels = ["稍後決定", "Not Now", "Never for This App"]
      let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
      for surface in [springboard, app] {
        let later = surface.buttons.matching(NSPredicate(format: "label IN %@", labels)).firstMatch
        if later.exists && later.isHittable {
          later.tap()
          return
        }
      }
    }
    // A fresh login can still have an iOS password sheet animating over the app.
    // Relaunch into the persisted session before registering this client as ready.
    app.terminate()
    app.launch()
    dismissSavePassword()
    let opener = find("copyProgressButton", app)
    wait(opener, 15)
    opener.tap()

    func exchange(_ reply: [String: Any]? = nil) async throws -> [String: Any] {
      var request = URLRequest(
        url: peer, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 45)
      if let reply {
        request.httpMethod = "POST"
        request.httpBody = try JSONSerialization.data(withJSONObject: reply)
      }
      let (data, response) = try await URLSession.shared.data(for: request)
      guard (response as? HTTPURLResponse)?.statusCode == 200 else {
        throw NSError(domain: "Stress coordinator unavailable", code: 1)
      }
      return try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    }
    _ = try await exchange(["ready": true])
    while true {
      let cmd = try await exchange()
      guard let action = cmd["action"] as? String else { continue }
      let seq = try XCTUnwrap(cmd["seq"] as? Int)
      let id = cmd["id"] as? String ?? ""
      var answer: [String: Any] = ["seq": seq, "id": id]
      do {
        let row = find("copyRow-" + id, app)
        let progress = row.staticTexts["copyBytes"]
        let label = cmd["button"] as? String ?? ""
        switch action {
        case "finish": break
        case "reopen":
          app.terminate()
          app.launch()
          find("copyProgressButton", app).tap()
        case "tap":
          dismissSavePassword()
          let control = row.buttons[label]
          guard control.waitForExistence(timeout: 30) else { throw StressError("Missing " + label) }
          control.tap()
        case "read":
          let marker = cmd["marker"] as? String ?? ""
          let reason = cmd["reason"] as? String ?? ""
          let growing = cmd["growing"] as? Bool ?? false
          if label == "清除此工作紀錄" {
            showJobHistory(app)
            revealJobAction(row.buttons[label], in: row, app: app)
          }
          var samples: [String] = []
          var last = ""
          let limit = Date().addingTimeInterval(80)
          while Date() < limit {
            if progress.exists && (label.isEmpty || row.buttons[label].exists) {
              let displayed = progress.label
              let amount =
                displayed.components(separatedBy: "/").first?.components(separatedBy: "·").last?
                .trimmingCharacters(in: .whitespaces) ?? ""
              let showsReason =
                reason.isEmpty
                || row.staticTexts.containing(NSPredicate(format: "label CONTAINS %@", reason))
                  .firstMatch.exists
              if displayed.contains(marker) || marker.isEmpty {
                if showsReason && displayed.contains("/") && !amount.isEmpty && amount != last
                  && amount != "0" && !amount.hasPrefix("0 ")
                {
                  last = amount
                  samples.append(displayed)
                  if samples.count == (growing ? 2 : 1) { break }
                }
              }
            }
            try await Task.sleep(for: .milliseconds(220))
          }
          guard samples.count == (growing ? 2 : 1) else {
            throw StressError(
              "Missing displayed progress for " + id + " " + label + " " + samples.description)
          }
          answer["labels"] = samples
          if cmd["capture"] as? Bool == true {
            shot("folder-\(seq)-\(pad ? "ipad" : "iphone")", app)
          }
        default: throw StressError("Unknown command " + action)
        }
      } catch {
        answer["error"] = String(describing: error)
        _ = try await exchange(answer)
        throw error
      }
      _ = try await exchange(answer)
      if action == "finish" { break }
    }
  }
  private struct StressError: Error, CustomStringConvertible {
    let description: String
    init(_ description: String) { self.description = description }
  }
  private func awaitConfirmation(_ predicate: NSPredicate, on element: XCUIElement) -> Bool {
    XCTWaiter.wait(
      for: [XCTNSPredicateExpectation(predicate: predicate, object: element)], timeout: 15)
      == .completed
  }
  func testUndoInJobPanel() async throws {
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_DESIGN_FIXTURE"] == "1",
      let base = env["FINDER_TEST_URL"].flatMap(URL.init(string:)),
      ["localhost", "127.0.0.1"].contains(base.host), let user = env["FINDER_TEST_USER"],
      let pass = env["FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Use the local Finder fixtures") }
    let app = try login()
    let service = JobTestService(base: base, password: pass)
    _ = try await service.api("auth/login", "POST", query: ["username": user], login: true)
    let name = "/job-" + String(UUID().uuidString.prefix(7)) + ".txt"
    let original = "Synthetic file sent to Trash"
    let replacement = "Synthetic replacement at the original path"
    try await service.seed("Files", path: name, text: original)
    let data = try await service.api(
      "finder/jobs", "POST",
      body: [
        "requestId": UUID().uuidString, "kind": "trash",
        "items": [["fromSource": "Files", "fromPath": name]],
      ])
    let job = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    let id = try XCTUnwrap(job["id"] as? String)
    find("copyProgressButton", app).tap()
    showJobHistory(app)
    let row = find("copyRow-" + id, app)
    let undo = find("undoJob-" + id, app)
    revealJobAction(row.buttons["undoJob-" + id], in: row, app: app)
    try await service.seed("Files", path: name, text: replacement)
    if undo.isHittable {
      undo.tap()
    } else {
      undo.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
    }
    let keepBoth = find("collision-keepBoth", app)
    wait(keepBoth, 15)
    keepBoth.tap()
    var restored = false
    let deadline = Date().addingTimeInterval(15)
    while Date() < deadline {
      let list =
        try JSONSerialization.jsonObject(with: await service.api("finder/jobs")) as? [[String: Any]]
      if list?.contains(where: {
        $0["kind"] as? String == "restore" && $0["name"] as? String == String(name.dropFirst())
          && $0["state"] as? String == "completed"
      }) == true {
        restored = true
        break
      }
      try await Task.sleep(for: .milliseconds(120))
    }
    XCTAssertTrue(restored)
    let renamed = String(name.dropLast(4)) + " (restored 1).txt"
    for (path, expected) in [(name, replacement), (renamed, original)] {
      let result = try await service.api("resources/download", query: ["source": "Files", "file": path])
      XCTAssertEqual(String(decoding: result, as: UTF8.self), expected, path)
    }
    _ = try await service.api("auth/logout", "POST")
  }
  func testPhoneDesign() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .phone)
    XCUIDevice.shared.orientation = .portrait
    let app = try login()
    shot("phone-browse", app)
    find("source-Files", app).tap()
    menu(app)
    find("view-list", app).tap()
    let doc = find("entry-會議紀錄.txt", app)
    wait(doc)
    doc.tap()
    wait(find("previewText", app))
    XCTAssertTrue(find("previewText", app).label.contains("範例工作紀錄"))
    shot("phone-text", app)
    find("previewDone", app).tap()
    let pdf = find("entry-項目簡介.pdf", app)
    pdf.tap()
    wait(find("pdfPage", app), 12)
    app.buttons["PDF 下一頁"].tap()
    XCTAssertEqual(find("pdfPage", app).label, "第 2 / 2 頁")
    wait(app.staticTexts["項目簡介.pdf"].firstMatch)
    shot("phone-pdf", app)
    let next = app.buttons["下一個檔案"]
    let prev = app.buttons["上一個檔案"]
    let movedForward = next.isEnabled
    (movedForward ? next : prev).tap()
    XCTAssertTrue(find("pdfPage", app).waitForNonExistence(timeout: 5))
    (movedForward ? prev : next).tap()
    wait(find("pdfPage", app))
    XCTAssertEqual(find("pdfPage", app).label, "第 1 / 2 頁")
    find("previewDone", app).tap()
    menu(app)
    find("view-icons", app).tap()
    shot("phone-icons", app)
    menu(app)
    app.buttons["選取"].tap()
    doc.tap()
    pdf.tap()
    wait(app.staticTexts["已選取 2 個項目"])
    app.buttons["完成"].tap()
    XCUIDevice.shared.orientation = .landscapeLeft
    wait(find("entry-工作文件", app))
    shot("phone-landscape", app)
    XCUIDevice.shared.orientation = .portrait
    find("entry-工作文件", app).tap()
    find("entry-十一月", app).tap()
    wait(find("entry-備忘.txt", app))
    find("crumb-Files", app).tap()
    wait(doc)
    app.tabBars.buttons["最近項目"].tap()
    wait(doc)
    app.tabBars.buttons["搜尋"].tap()
    let search = app.searchFields.firstMatch
    wait(search)
    search.tap()
    search.typeText("會議紀錄")
    wait(find("hit-會議紀錄.txt", app), 12)
    find("hit-會議紀錄.txt", app).tap()
    wait(find("previewText", app))
    find("previewDone", app).tap()
  }
  func testPhoneImageAndMedia() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .phone)
    XCUIDevice.shared.orientation = .portrait
    let app = try login()
    find("source-Files", app).tap()
    find("entry-相片", app).tap()
    let image = find("entry-色辦.png", app)
    wait(image)
    image.tap()
    wait(find("影像預覽", app))
    find("previewDone", app).tap()
    let clip = find("entry-測試影片.mp4", app)
    clip.tap()
    wait(find("mediaPreview", app), 18)
    find("previewDone", app).tap()
    wait(clip)
  }
  func testTrackpadMarqueeAndBatchShare() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    let env = ProcessInfo.processInfo.environment
    let name = try XCTUnwrap(env["FINDER_FILES_FOLDER"])
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    find("source-Files", app).tap()
    find("view-icons", app).tap()
    let folder = find("entry-" + name, app)
    XCTAssertTrue(folder.waitForExistence(timeout: 8))
    folder.tap()
    app.typeKey("o", modifierFlags: .command)
    let first = find("entry-Sample-1.txt", app)
    let second = find("entry-Sample-2.txt", app)
    let third = find("entry-Sample-3.txt", app)
    XCTAssertTrue(third.waitForExistence(timeout: 8))
    let origin = app.coordinate(withNormalizedOffset: .zero)
    func marqueeCoordinates() -> (start: XCUICoordinate, end: XCUICoordinate) {
      let firstRow = first.frame, secondRow = second.frame
      return (
        origin.withOffset(CGVector(dx: secondRow.midX, dy: secondRow.maxY + 40)),
        origin.withOffset(CGVector(dx: firstRow.midX, dy: firstRow.maxY - 8))
      )
    }
    let finger = marqueeCoordinates()
    finger.start.press(forDuration: 0.1, thenDragTo: finger.end)
    XCTAssertFalse(first.isSelected || second.isSelected)
    // The direct finger scrolls the grid. Measure the visible row again for the pointer.
    let pointer = marqueeCoordinates()
    pointer.start.click(forDuration: 0.15, thenDragTo: pointer.end)
    XCTAssertTrue(app.staticTexts["已選取 2 個項目"].waitForExistence(timeout: 3))
    XCTAssertTrue(first.isSelected && second.isSelected)
    XCTAssertFalse(third.isSelected)
    shot("Trackpad marquee selects two", app)
    find("toolbarShare", app).tap()
    let activity = app.otherElements["ActivityListView"]
    let save = app.descendants(matching: .any).matching(
      NSPredicate(
        format: "label IN %@",
        ["儲存到檔案", "儲存至檔案", "Save to Files", "儲存到「檔案」", "儲存至「檔案」"])
    ).firstMatch
    XCTAssertTrue(save.waitForExistence(timeout: 12) || activity.exists)
    shot("Share selected files", app)
  }
  func testPadKeyboardGetInfo() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    find("source-Files", app).tap()
    find("view-icons", app).tap()
    let file = find("entry-會議紀錄.txt", app)
    wait(file)
    file.tap()
    app.typeKey("i", modifierFlags: .command)
    let info = find("itemInfoName", app)
    wait(info)
    XCTAssertEqual(info.label, "會議紀錄.txt")
    app.typeKey(.delete, modifierFlags: .command)
    XCTAssertTrue(info.exists)
    app.buttons["完成"].firstMatch.tap()
    XCTAssertTrue(info.waitForNonExistence(timeout: 5))
    let nextFile = find("entry-項目簡介.pdf", app)
    nextFile.tap()
    app.typeKey("i", modifierFlags: .command)
    wait(info)
    XCTAssertEqual(info.label, "項目簡介.pdf")
    app.buttons["完成"].firstMatch.tap()
    XCTAssertTrue(info.waitForNonExistence(timeout: 5))
  }
  func testPadFullscreenFinder() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    find("source-Files", app).tap()
    func mode(_ name: String) {
      var control = find("view-" + name, app)
      if !control.exists {
        find("viewMenu", app).tap()
        control = find("view-" + name, app)
      }
      wait(control)
      control.tap()
    }
    mode("icons")
    let note = find("entry-會議紀錄.txt", app)
    wait(note)
    shot("ipad-icons", app)
    note.tap()
    XCTAssertFalse(find("previewDone", app).exists)
    note.doubleTap()
    wait(find("previewText", app))
    XCTAssertTrue(find("previewText", app).label.contains("範例工作紀錄"))
    find("closePreviewWindow", app).tap()
    mode("list")
    wait(find("entry-項目簡介.pdf", app))
    shot("ipad-list", app)
    mode("columns")
    find("entry-工作文件", app).tap()
    wait(find("column-/工作文件", app))
    wait(find("entry-十一月", app))
    shot("ipad-columns", app)
    app.buttons["返回"].tap()
    wait(find("entry-項目簡介.pdf", app))
    mode("gallery")
    find("entry-項目簡介.pdf", app).tap()
    wait(find("pdfPage", app), 12)
    app.buttons["PDF 下一頁"].tap()
    XCTAssertEqual(find("pdfPage", app).label, "第 2 / 2 頁")
    shot("ipad-gallery", app)
    let photo = find("entry-範例相片.jpg", app)
    if photo.exists {
      photo.tap()
      wait(find("影像預覽", app))
      shot("ipad-gallery-photo", app)
    }
    XCUIDevice.shared.orientation = .portrait
    wait(find("entry-項目簡介.pdf", app))
    shot("ipad-portrait", app)
    find("source-Archive", app).tap()
    wait(find("entry-封存", app))
    mode("icons")
    find("source-Files", app).tap()
    XCUIDevice.shared.orientation = .landscapeLeft
  }
  func testPhoneCrossSourceAndTrashConflict() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .phone)
    XCUIDevice.shared.orientation = .portrait
    let app = try login()
    find("source-Files", app).tap()
    menu(app)
    find("view-list", app).tap()
    let name = "qa-" + String(UUID().uuidString.prefix(6))
    func create(_ text: String) {
      menu(app)
      app.buttons["新增空白檔案"].tap()
      let f = app.textFields["名稱"]
      wait(f)
      f.tap()
      f.typeText(text)
      app.navigationBars["新增檔案"].buttons["完成"].tap()
      let created = find("entry-" + text, app)
      if !created.waitForExistence(timeout: 3) { app.swipeUp() }
      wait(created)
    }
    create(name)
    var item = find("entry-" + name, app)
    item.press(forDuration: 0.8)
    app.buttons["複製至…"].tap()
    app.buttons["Archive"].tap()
    app.buttons["選擇此位置"].tap()
    wait(item)
    item.press(forDuration: 0.8)
    app.buttons["移到回收筒"].tap()
    XCTAssertTrue(item.waitForNonExistence(timeout: 8))
    create(name)
    app.navigationBars.buttons.element(boundBy: 0).tap()
    find("trashSidebar", app).tap()
    let removed = find("trash-" + name, app)
    wait(removed)
    removed.tap()
    app.buttons["完成"].tap()
    let field = app.textFields["完整目的路徑（包括檔名）"]
    wait(field)
    XCTAssertTrue(
      app.staticTexts.containing(NSPredicate(format: "label CONTAINS %@", "同名")).firstMatch
        .waitForExistence(timeout: 6))
    app.buttons["揀選另一個位置"].tap()
    app.buttons["工作文件"].tap()
    app.buttons["選擇此位置"].tap()
    app.buttons["完成"].tap()
    XCTAssertTrue(removed.waitForNonExistence(timeout: 10))
    wait(find("restoreNotice", app))
    app.navigationBars.buttons.element(boundBy: 0).tap()
    find("source-Archive", app).tap()
    item = find("entry-" + name, app)
    wait(item)
  }
}

private struct JobTestService {
  private struct Receipt: Decodable {
    let id: String
    let state: String
    let reason: String
  }

  let base: URL, password: String
  let session = URLSession(configuration: .ephemeral)

  func seed(_ source: String, path: String, text: String? = nil) async throws {
    let bytes = text.map { Data($0.utf8) }
    var item: [String: Any] = ["toSource": source, "toPath": path]
    if let bytes { item["size"] = bytes.count }
    let payload = ["requestId": UUID().uuidString, "kind": bytes == nil ? "mkdir" : "upload", "items": [item]] as [String: Any]
    let decoder = JSONDecoder()
    var receipt = try decoder.decode(Receipt.self, from: await api("finder/jobs", "POST", body: payload))
    let route = "finder/jobs/" + receipt.id
    if let bytes {
      _ = try await api(route + "/input/0", "PUT", query: ["offset": "0"], bytes: bytes)
    }
    let deadline = Date().addingTimeInterval(10)
    while receipt.state != "completed" && receipt.state != "failed" && Date() < deadline {
      try await Task.sleep(for: .milliseconds(120))
      receipt = try decoder.decode(Receipt.self, from: await api(route))
    }
    XCTAssertEqual(receipt.state, "completed", receipt.reason)
  }

  func api(
    _ route: String, _ method: String = "GET", query: [String: String] = [:],
    body: [String: Any]? = nil, login: Bool = false, bytes: Data? = nil
  ) async throws -> Data {
    var components = URLComponents(
      url: base.appendingPathComponent("api/" + route), resolvingAgainstBaseURL: false)!
    components.queryItems = query.map { URLQueryItem(name: $0.key, value: $0.value) }
    var request = URLRequest(url: components.url!)
    request.httpMethod = method
    if login { request.setValue(password, forHTTPHeaderField: "X-Password") }
    if let bytes {
      request.httpBody = bytes
      request.setValue("application/octet-stream", forHTTPHeaderField: "Content-Type")
    }
    if let body {
      request.setValue("application/json", forHTTPHeaderField: "Content-Type")
      request.httpBody = try JSONSerialization.data(withJSONObject: body)
    }
    let (data, response) = try await session.data(for: request)
    let status = (response as? HTTPURLResponse)?.statusCode ?? 0
    XCTAssertTrue((200...299).contains(status), "\(method) \(route) returned \(status)")
    return data
  }
}

extension FinderDesignTests {
  func testPadItemDragAndSpringLoading() async throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_DRAG_QA"] == "1", let url = env["FINDER_TEST_URL"].flatMap(URL.init(string:)),
      url.host == "127.0.0.1", let user = env["FINDER_TEST_USER"],
      let password = env["FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Requires the disposable local two-source drag fixture.") }
    let api = JobTestService(base: url, password: password)
    _ = try await api.api("auth/login", "POST", query: ["username": user], login: true)
    let name = "000-Drag-" + UUID().uuidString.prefix(7)
    let root = "/" + name
    func seed(_ path: String, folder: Bool = false) async throws {
      _ = try await api.api(
        "resources", "POST",
        query: [
          "source": "Files", "path": path, "isDir": String(folder),
        ], bytes: folder ? nil : Data(path.utf8))
    }
    try await seed(root, folder: true)
    for directory in ["A", "B", "C", "D", "E"] { try await seed(root + "/" + directory, folder: true) }
    let copied = name + "-gallery.txt"
    try await seed(root + "/D/child.txt")
    try await seed(root + "/E/child.txt")
    for file in ["one.txt", "two.txt", "three.txt", "four.txt", copied] {
      try await seed(root + "/" + file)
    }
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    app.terminate()
    app.launchArguments = []
    app.launch()
    func entry(_ name: String) -> XCUIElement { find("entry-" + name, app) }
    func persisted(_ file: String, in folder: String) async throws {
      let destination = root + "/" + folder
      let until = Date().addingTimeInterval(8)
      struct Listing: Decodable { struct File: Decodable { let name: String }; let files: [File]? }
      func names(_ path: String) async throws -> [String] {
        let data = try await api.api(
          "resources", query: ["source": "Files", "path": path, "viewTokens": "false"])
        return try JSONDecoder().decode(Listing.self, from: data).files?.map(\.name) ?? []
      }
      while !(try await names(destination)).contains(file) && Date() < until {
        try await Task.sleep(for: .milliseconds(180))
      }
      let current = try await names(destination), original = try await names(root)
      XCTAssertTrue(
        current.contains(file), "Missing server destination " + destination + "/" + file)
      XCTAssertFalse(original.contains(file), "Server still lists moved source")
      let data = try await api.api(
        "resources/download", query: ["source": "Files", "file": destination + "/" + file])
      XCTAssertEqual(data, Data((root + "/" + file).utf8))
    }

    find("source-Files", app).tap()
    find("view-icons", app).tap()
    wait(entry(name))
    entry(name).doubleTap()
    wait(entry("one.txt"))
    XCTAssertFalse(entry("one.txt").isSelected)
    entry("one.txt").click(forDuration: 0, thenDragTo: entry("A"))
    try await persisted("one.txt", in: "A")
    find("view-list", app).tap()
    XCTAssertFalse(entry("two.txt").isSelected)
    entry("two.txt").press(
      forDuration: 0.9, thenDragTo: entry("B"), withVelocity: .fast, thenHoldForDuration: 1.1)
    try await persisted("two.txt", in: "B")
    wait(find("crumb-B", app))
    find("crumb-" + name, app).tap()
    find("newFinderTab", app).tap()
    entry("C").doubleTap()
    wait(find("dockTab-C", app))
    find("dockTab-" + name, app).tap()
    wait(entry("three.txt"))
    entry("three.txt").click(
      forDuration: 0.12, thenDragTo: find("dockTab-C", app),
      withVelocity: .fast, thenHoldForDuration: 1.1)
    try await persisted("three.txt", in: "C")
    wait(entry("three.txt"))
    find("dockTab-" + name, app).tap()
    entry("four.txt").press(
      forDuration: 0.8, thenDragTo: find("finderTab-C", app),
      withVelocity: .fast, thenHoldForDuration: 1.1)
    try await persisted("four.txt", in: "C")
    wait(entry("four.txt"))

    find("dockTab-" + name, app).tap()
    find("view-columns", app).tap()
    let column = find("column-" + root, app)
    wait(column)
    let directory = column.descendants(matching: .any).matching(identifier: "entry-D").firstMatch
    let destination = column.descendants(matching: .any).matching(identifier: "entry-C").firstMatch
    XCTAssertFalse(directory.isSelected)
    XCTAssertEqual(directory.frame.midY - destination.frame.midY, directory.frame.height, accuracy: 1)
    directory.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.48)).click(
      forDuration: 0.01,
      thenDragTo: destination.coordinate(withNormalizedOffset: CGVector(dx: 0.45, dy: 0.5)),
      withVelocity: .fast, thenHoldForDuration: 0.08)
    XCTAssertTrue(directory.waitForNonExistence(timeout: 8))
    let nested = try await api.api(
      "resources/download", query: ["source": "Files", "file": root + "/C/D/child.txt"])
    XCTAssertEqual(nested, Data((root + "/D/child.txt").utf8))
    let next = column.descendants(matching: .any).matching(identifier: "entry-E").firstMatch
    wait(next)
    let firstFrame = next.frame, lastFrame = destination.frame
    XCTAssertEqual(firstFrame.midY - lastFrame.midY, firstFrame.height, accuracy: 1)
    let screen = app.coordinate(withNormalizedOffset: .zero)
    let fingerStart = screen.withOffset(CGVector(dx: firstFrame.minX + 16, dy: firstFrame.midY))
    let fingerEnd = screen.withOffset(CGVector(dx: lastFrame.minX + 16, dy: lastFrame.midY))
    fingerStart.press(forDuration: 0.85, thenDragTo: fingerEnd, withVelocity: .fast, thenHoldForDuration: 0.08)
    XCTAssertTrue(next.waitForNonExistence(timeout: 8))
    let secondChild = try await api.api(
      "resources/download", query: ["source": "Files", "file": root + "/C/E/child.txt"])
    XCTAssertEqual(secondChild, Data((root + "/E/child.txt").utf8))
    find("view-gallery", app).tap()
    wait(entry(copied))
    entry(copied).press(
      forDuration: 0.8, thenDragTo: find("source-Archive", app), withVelocity: .fast,
      thenHoldForDuration: 1.1)
    wait(entry(copied))
    wait(find("crumb-Archive", app))
    let copy = try await api.api(
      "resources/download", query: ["source": "Archive", "file": "/" + copied])
    let original = try await api.api(
      "resources/download", query: ["source": "Files", "file": root + "/" + copied])
    XCTAssertEqual(copy, original)
    XCTAssertEqual(copy, Data((root + "/" + copied).utf8))
  }

  func testPadFileKeepsSecondaryClickAndTouchMenu() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    find("source-Files", app).tap()
    find("view-icons", app).tap()
    let file = find("entry-會議紀錄.txt", app)
    wait(file)
    for pointer in [true, false] {
      if pointer { file.rightClick() } else { file.press(forDuration: 0.85) }
      let info = app.buttons["取得資料"].firstMatch
      wait(info)
      info.tap()
      let name = find("itemInfoName", app)
      wait(name)
      XCTAssertEqual(name.label, "會議紀錄.txt")
      app.buttons["完成"].firstMatch.tap()
      XCTAssertTrue(name.waitForNonExistence(timeout: 5))
    }
  }

  private func dragJobIDs(_ api: JobTestService) async throws -> Set<String> {
    let data = try await api.api("finder/jobs")
    let jobs = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [[String: Any]])
    return Set(try jobs.map { try XCTUnwrap($0["id"] as? String) })
  }

  private func dragEntryNames(_ api: JobTestService, in path: String) async throws -> Set<String> {
    let data = try await api.api("resources", query: ["source": "Files", "path": path])
    let listing = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
    let entries = ["files", "folders"].flatMap { listing[$0] as? [[String: Any]] ?? [] }
    return Set(try entries.map { try XCTUnwrap($0["name"] as? String) })
  }

  func testOrdinaryPadDragMatrix() async throws {
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_DRAG_QA"] == "1", let base = env["FINDER_TEST_URL"].flatMap(URL.init(string:)),
      base.host == "127.0.0.1", let user = env["FINDER_TEST_USER"], let pass = env["FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Use a fresh disposable local Finder drag fixture.") }
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    let api = JobTestService(base: base, password: pass)
    _ = try await api.api("auth/login", "POST", query: ["username": user], login: true)
    let tag = UUID().uuidString.prefix(5)
    let cases: [(view: String, pointer: Bool, hold: TimeInterval, folder: Bool)] = [
      ("icons", true, 0, false), ("icons", false, 0.85, false),
      ("list", true, 0.01, false), ("list", true, 0.8, false),
      ("columns", true, 0.01, true), ("columns", false, 0.85, true),
    ]
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    app.terminate()
    app.launchArguments = []
    for (index, sample) in cases.enumerated() {
      let name = "00-\(tag)-\(index)" + (sample.folder ? "" : ".txt")
      let path = "/" + name, child = sample.folder ? "/child.txt" : ""
      let bytes = Data(("private drag fixture " + name).utf8)
      if sample.folder {
        _ = try await api.api("resources", "POST", query: ["source": "Files", "path": path, "isDir": "true"])
      }
      _ = try await api.api("resources", "POST", query: ["source": "Files", "path": path + child], bytes: bytes)
      app.launch()
      find("source-Files", app).tap()
      find("view-" + sample.view, app).tap()
      let file = find("entry-" + name, app), target = find("entry-工作文件", app)
      wait(file)
      wait(target)
      XCTAssertFalse(file.isSelected)
      let screen = app.coordinate(withNormalizedOffset: .zero)
      let source = file.frame, destination = target.frame
      let x = source.minX + source.width * (sample.view == "list" ? 0.72 : 0.5)
      let from = screen.withOffset(CGVector(dx: x, dy: source.minY + source.height * 0.48))
      let to = screen.withOffset(CGVector(dx: destination.minX + destination.width * 0.45, dy: destination.midY))
      print("Ordinary drag \(index): \(sample), source=\(source) target=\(destination)")
      let prior = try await dragJobIDs(api)
      if sample.pointer {
        from.click(forDuration: sample.hold, thenDragTo: to, withVelocity: .fast, thenHoldForDuration: 0.08)
      } else {
        from.press(forDuration: sample.hold, thenDragTo: to, withVelocity: .fast, thenHoldForDuration: 0.08)
      }
      XCTAssertFalse(app.buttons["取得資料"].exists)
      for _ in 0..<20 {
        if try await dragEntryNames(api, in: "/工作文件").contains(name) { break }
        try await Task.sleep(for: .milliseconds(200))
      }
      let destinationNames = try await dragEntryNames(api, in: "/工作文件")
      let sourceNames = try await dragEntryNames(api, in: "/")
      XCTAssertTrue(destinationNames.contains(name))
      XCTAssertFalse(sourceNames.contains(name))
      let result = try await api.api("resources/download", query: ["source": "Files", "file": "/工作文件" + path + child])
      XCTAssertEqual(result, bytes)
      let jobs = try await dragJobIDs(api).subtracting(prior)
      XCTAssertEqual(jobs.count, 1)
      print("Ordinary drag \(index) moved \(result.count) bytes, jobs=\(jobs.count)")
      app.terminate()
    }
  }

  func testPadColumnFolderTouchAndPointer() async throws {
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_DRAG_QA"] == "1", let base = env["FINDER_TEST_URL"].flatMap(URL.init(string:)),
      base.host == "127.0.0.1", let user = env["FINDER_TEST_USER"], let pass = env["FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Use the disposable local Finder drag fixture.") }
    let api = JobTestService(base: base, password: pass)
    _ = try await api.api("auth/login", "POST", query: ["username": user], login: true)
    let tag = UUID().uuidString.prefix(5), top = "000-000-Grip-" + tag
    let root = "/" + top
    let icon = "00-" + tag + "-5", name = "01-Quarterly-Invoices-" + tag
    let pointer = "02-Statement-" + tag, target = "03-Destination", blank = "04-" + tag + "-5"
    let sources = [pointer, name, icon, blank]
    let scrollFolders = (0..<35).map { String(format: "z-scroll-%02d", $0) }
    for path in [root] + (sources + [target] + scrollFolders).map({ root + "/" + $0 }) {
      _ = try await api.api("resources", "POST", query: ["source": "Files", "path": path, "isDir": "true"])
    }
    for name in sources {
      let path = root + "/" + name + "/child.txt"
      _ = try await api.api("resources", "POST", query: ["source": "Files", "path": path], bytes: Data(path.utf8))
    }
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    app.terminate()
    app.launchArguments = []
    app.launch()
    find("source-Files", app).tap()
    find("view-icons", app).tap()
    find("entry-" + top, app).doubleTap()
    find("view-columns", app).tap()
    let column = find("column-" + root, app)
    wait(column)
    let screen = app.coordinate(withNormalizedOffset: .zero)
    for sourceName in sources {
      let before = try await dragJobIDs(api)
      let source = column.descendants(matching: .any).matching(identifier: "entry-" + sourceName).firstMatch
      let dest = column.descendants(matching: .any).matching(identifier: "entry-" + target).firstMatch
      wait(source)
      wait(dest)
      XCTAssertFalse(source.isSelected)
      let fromRow = source.frame, toRow = dest.frame
      XCTAssertEqual(abs(fromRow.midY - toRow.midY), 36, accuracy: 1)
      let x: CGFloat
      switch sourceName {
      case icon: x = fromRow.minX + 16
      case blank: x = fromRow.maxX - 36
      default: x = fromRow.minX + 90
      }
      let from = screen.withOffset(CGVector(dx: x, dy: fromRow.midY))
      let to = screen.withOffset(CGVector(dx: x, dy: toRow.midY))
      if sourceName == pointer {
        from.click(forDuration: 0.01, thenDragTo: to, withVelocity: .fast, thenHoldForDuration: 0.08)
      } else {
        from.press(forDuration: 0.85, thenDragTo: to, withVelocity: .fast, thenHoldForDuration: 0.08)
      }
      XCTAssertTrue(source.waitForNonExistence(timeout: 8))
      let original = root + "/" + sourceName + "/child.txt"
      let bytes = try await api.api("resources/download", query: [
        "source": "Files", "file": root + "/" + target + "/" + sourceName + "/child.txt",
      ])
      XCTAssertEqual(bytes, Data(original.utf8))
      let data = try await api.api("resources", query: ["source": "Files", "path": root])
      let listing = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
      let folders = try XCTUnwrap(listing["folders"] as? [[String: Any]]).compactMap { $0["name"] as? String }
      XCTAssertTrue(folders.contains(target))
      XCTAssertFalse(folders.contains(sourceName))
      let newJobs = try await dragJobIDs(api).subtracting(before)
      XCTAssertEqual(newJobs.count, 1, sourceName)
      print("Column move \(sourceName), jobs=\(newJobs.count), bytes=\(bytes.count)")

    }

    let before = try await dragJobIDs(api)
    let dest = column.descendants(matching: .any).matching(identifier: "entry-" + target).firstMatch
    let row = dest.frame
    screen.withOffset(CGVector(dx: row.minX + 75, dy: row.midY)).press(forDuration: 0.85)
    let info = app.descendants(matching: .any).matching(NSPredicate(format: "label == %@", "取得資料")).firstMatch
    wait(info)
    info.tap()
    let infoName = find("itemInfoName", app)
    wait(infoName)
    XCTAssertEqual(infoName.label, target)
    app.buttons["完成"].tap()
    XCTAssertTrue(infoName.waitForNonExistence(timeout: 5))
    let afterMenu = try await dragJobIDs(api)
    XCTAssertEqual(afterMenu, before)

    let anchor = column.descendants(matching: .any).matching(identifier: "entry-z-scroll-08").firstMatch
    wait(anchor)
    let start = anchor.frame
    let x = start.minX + 65
    let finger = screen.withOffset(CGVector(dx: x, dy: start.midY))
    finger.press(forDuration: 0, thenDragTo: screen.withOffset(CGVector(dx: x, dy: start.midY - 110)),
                 withVelocity: .slow, thenHoldForDuration: 0)
    XCTAssertGreaterThan(start.midY - anchor.frame.midY, 20)
    XCTAssertFalse(info.exists)
    let afterScroll = try await dragJobIDs(api)
    XCTAssertEqual(afterScroll, before)
    let folders = try await dragEntryNames(api, in: root)
    XCTAssertTrue(folders.contains("z-scroll-08"))
  }

  func testPadColumnFolderKeepsNativeMenu() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    find("source-Files", app).tap()
    find("view-columns", app).tap()
    let folder = find("entry-工作文件", app)
    wait(folder)
    let origin = app.coordinate(withNormalizedOffset: .zero)
    for pointer in [true, false] {
      let row = folder.frame
      if pointer {
        origin.withOffset(CGVector(dx: row.minX + 16, dy: row.midY)).rightClick()
      } else {
        origin.withOffset(CGVector(dx: row.minX + 51, dy: row.midY)).press(forDuration: 0.85)
      }
      let info = app.descendants(matching: .any).matching(NSPredicate(format: "label == %@", "取得資料")).firstMatch
      wait(info)
      shot(pointer ? "native-secondary-menu" : "native-finger-menu", app)
      info.tap()
      let name = find("itemInfoName", app)
      wait(name)
      XCTAssertEqual(name.label, "工作文件")
      app.buttons["完成"].firstMatch.tap()
      XCTAssertTrue(name.waitForNonExistence(timeout: 5))
    }
  }

  func testPadReleaseInsidePopulatedSpringFolder() async throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_DRAG_QA"] == "1", let base = env["FINDER_TEST_URL"].flatMap(URL.init(string:)),
      base.host == "127.0.0.1", let user = env["FINDER_TEST_USER"], let pass = env["FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Use the disposable local Finder drag fixture.") }
    let api = JobTestService(base: base, password: pass)
    _ = try await api.api("auth/login", "POST", query: ["username": user], login: true)
    let name = "000-000-Spring-" + UUID().uuidString.prefix(6)
    let root = "/" + name
    for path in [root, root + "/To"] {
      _ = try await api.api("resources", "POST", query: ["source": "Files", "path": path, "isDir": "true"])
    }
    let original = root + "/move.txt", existing = root + "/To/existing.txt"
    for path in [original, existing] {
      _ = try await api.api("resources", "POST", query: ["source": "Files", "path": path], bytes: Data(path.utf8))
    }

    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    app.terminate()
    app.launchArguments = []
    app.launch()
    find("source-Files", app).tap()
    find("view-list", app).tap()
    find("entry-" + name, app).doubleTap()
    let file = find("entry-move.txt", app), folder = find("entry-To", app)
    wait(file)
    wait(folder)
    XCTAssertFalse(file.isSelected)
    let row = folder.frame
    let press = file.coordinate(withNormalizedOffset: CGVector(dx: 0.3, dy: 0.5))
    let release = folder.coordinate(withNormalizedOffset: CGVector(dx: 0.3, dy: 0.5))
    press.click(forDuration: 0.01, thenDragTo: release, withVelocity: .fast, thenHoldForDuration: 1.1)
    wait(find("crumb-To", app))
    let occupied = find("entry-existing.txt", app)
    wait(occupied)
    XCTAssertEqual(occupied.frame.midY, row.midY, accuracy: 2)
    wait(file)
    for (path, expected) in [(root + "/To/move.txt", original), (existing, existing)] {
      let bytes = try await api.api("resources/download", query: ["source": "Files", "file": path])
      XCTAssertEqual(bytes, Data(expected.utf8))
    }
    let listing = try await api.api("resources", query: ["source": "Files", "path": root])
    let directory = try XCTUnwrap(JSONSerialization.jsonObject(with: listing) as? [String: Any])
    let directories = try XCTUnwrap(directory["folders"] as? [[String: Any]])
    XCTAssertTrue(directories.contains { $0["name"] as? String == "To" })
    let files = try (directory["files"].map { try XCTUnwrap($0 as? [[String: Any]]) }) ?? []
    XCTAssertFalse(files.contains { $0["name"] as? String == "move.txt" })
    shot("Released into populated spring folder", app)
  }

  func testPadPreviewWindowDrag() throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login()
    find("source-Files", app).tap()
    find("view-icons", app).tap()
    for (name, bodyID) in [("項目簡介.pdf", "pdfPage"), ("會議紀錄.txt", "previewText")] {
      find("entry-" + name, app).doubleTap()
      let title = find("previewWindowTitle", app)
      wait(title)
      wait(find(bodyID, app))
      if bodyID == "pdfPage" { app.buttons["PDF 下一頁"].tap() }
      let before = title.frame
      let start = title.coordinate(withNormalizedOffset: CGVector(dx: 0.45, dy: 0.5))
      start.click(forDuration: 0, thenDragTo: start.withOffset(CGVector(dx: 80, dy: 40)))
      let moved = title.frame
      XCTAssertGreaterThan(moved.midX - before.midX, 45)
      XCTAssertGreaterThan(moved.midY - before.midY, 18)
      let touch = title.coordinate(withNormalizedOffset: CGVector(dx: 0.55, dy: 0.5))
      touch.press(forDuration: 0.3, thenDragTo: touch.withOffset(CGVector(dx: -95, dy: -48)))
      let placed = title.frame
      XCTAssertGreaterThan(moved.midX - placed.midX, 50)
      XCTAssertGreaterThan(moved.midY - placed.midY, 20)
      find("minimisePreviewWindow", app).tap()
      find("dockPreview-" + name, app).tap()
      XCTAssertEqual(title.frame.midX, placed.midX, accuracy: 3)
      XCTAssertEqual(title.frame.midY, placed.midY, accuracy: 3)
      if bodyID == "pdfPage" { XCTAssertEqual(find(bodyID, app).label, "第 2 / 2 頁") }
      shot("Restored dragged " + name, app)
      find("closePreviewWindow", app).tap()
    }
  }
}

extension FinderDesignTests {
  func testFloatingDockAboveStatus() throws {
    let pad = UIDevice.current.userInterfaceIdiom == .pad
    XCUIDevice.shared.orientation = pad ? .landscapeLeft : .portrait
    let app = try login()
    find("source-Files", app).tap()
    let dock = find("finderDock", app), tile = find("dockTab-Files", app)
    let status = find("finderStatusBar", app)
    wait(tile)
    wait(status)
    XCTAssertEqual(dock.frame.midX, status.frame.midX, accuracy: 1)
    XCTAssertEqual(dock.frame.height, 50, accuracy: 1)
    XCTAssertEqual(dock.frame.width, 122.5, accuracy: 1)
    XCTAssertFalse(find("minimiseFinderTab", app).exists)
    XCTAssertEqual(status.frame.minY - dock.frame.maxY, 8, accuracy: 1)
    XCTAssertEqual(tile.frame.height, 44, accuracy: 1)
    XCTAssertEqual(tile.frame.minX - dock.frame.minX, 3, accuracy: 1)
    XCTAssertEqual(tile.frame.minY - dock.frame.minY, 3, accuracy: 1)
    XCTAssertTrue(tile.isHittable)
    XCTAssertTrue(find("newFinderTab", app).isHittable)
    print("FLOATING_DOCK shell=\(dock.frame) tile=\(tile.frame) status=\(status.frame)")
    shot(pad ? "iPad floating folder Dock" : "iPhone floating folder Dock", app)

    if pad {
      // A touch beside the floating capsule must reach the file pane.
      find("view-icons", app).tap()
      let file = find("entry-會議紀錄.txt", app)
      file.tap()
      XCTAssertTrue(file.isSelected)
      let origin = app.coordinate(withNormalizedOffset: .zero)
      origin.withOffset(CGVector(dx: dock.frame.maxX + 12, dy: dock.frame.midY)).tap()
      XCTAssertFalse(file.isSelected)
    }
    find("newFinderTab", app).tap()
    XCTAssertEqual(app.buttons.matching(identifier: "dockTab-Files").count, 2)
    if pad {
      find("source-Archive", app).tap()
      wait(find("dockTab-Archive", app))
      find("dockTab-Files", app).tap()
      wait(find("entry-會議紀錄.txt", app))
      XCTAssertTrue(find("dockTab-Files", app).isSelected)
    }
  }
}

extension FinderDesignTests {
  func testPadReadOnlySpringDoesNotSubmit() async throws {
    try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .pad)
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_DRAG_QA"] == "1",
      let base = env["FINDER_TEST_URL"].flatMap(URL.init(string:)),
      base.host == "127.0.0.1", let writer = env["FINDER_TEST_USER"],
      let pass = env["FINDER_TEST_PASSWORD"],
      let reader = env["FINDER_READER_USER"], let readPass = env["FINDER_READER_PASSWORD"]
    else {
      throw XCTSkip("Requires the disposable two-role Finder drag fixture.")
    }
    let author = JobTestService(base: base, password: pass),
      observer = JobTestService(base: base, password: readPass)
    _ = try await author.api("auth/login", "POST", query: ["username": writer], login: true)
    _ = try await observer.api("auth/login", "POST", query: ["username": reader], login: true)
    let folder = "000-Spring-" + UUID().uuidString.prefix(7)
    _ = try await author.api(
      "resources", "POST", query: ["source": "Files", "path": "/唯讀/" + folder, "isDir": "true"])
    let before = try await observer.api("finder/jobs")
    XCUIDevice.shared.orientation = .landscapeLeft
    let app = try login(true)
    find("source-Files", app).tap()
    find("view-icons", app).tap()
    let item = find("entry-visible.txt", app)
    wait(item)
    item.click(
      forDuration: 0.12, thenDragTo: find("entry-" + folder, app), withVelocity: .fast,
      thenHoldForDuration: 1.1)
    wait(find("crumb-" + folder, app))
    XCTAssertFalse(item.exists)
    let after = try await observer.api("finder/jobs")
    XCTAssertEqual(before, after, "A view-only hover and release must not enqueue a job.")
    find("crumb-Files", app).tap()
    wait(item)
  }
}

extension FinderDesignTests {
  func testDockScrollAndDragSelection() async throws {
    let pad = UIDevice.current.userInterfaceIdiom == .pad
    let env = ProcessInfo.processInfo.environment
    guard env["FINDER_DRAG_QA"] == "1",
      let base = env["FINDER_TEST_URL"].flatMap(URL.init(string:)),
      base.host == "127.0.0.1", let user = env["FINDER_TEST_USER"],
      let pass = env["FINDER_TEST_PASSWORD"]
    else { throw XCTSkip("Requires the isolated Finder drag fixture.") }
    let api = JobTestService(base: base, password: pass)
    _ = try await api.api("auth/login", "POST", query: ["username": user], login: true)
    let folder = "000-0-Scroll-" + UUID().uuidString.prefix(6), root = "/" + folder
    for path in [root, root + "/To"] {
      _ = try await api.api(
        "resources", "POST", query: ["source": "Files", "path": path, "isDir": "true"])
    }
    let files = (0..<40).map { String(format: "%02d.txt", $0) }
    for file in files {
      _ = try await api.api(
        "resources", "POST", query: ["source": "Files", "path": root + "/" + file],
        bytes: Data(file.utf8))
    }
    XCUIDevice.shared.orientation = pad ? .landscapeLeft : .portrait
    let app = try login()
    find("source-Files", app).tap()
    if pad { find("view-list", app).tap() }
    let entry = find("entry-" + folder, app)
    wait(entry)
    if pad { entry.doubleTap() } else { entry.tap() }
    let first = find("entry-00.txt", app), second = find("entry-01.txt", app)
    wait(first)
    if pad {
      first.tap()
      app.typeKey(.downArrow, modifierFlags: .shift)
      XCTAssertTrue(first.isSelected && second.isSelected)
      let target = find("entry-To", app)
      print("Selected files at \(first.frame), destination at \(target.frame)")
      first.click(forDuration: 0.12, thenDragTo: target, withVelocity: .slow, thenHoldForDuration: 0.15)
      XCTAssertTrue(first.waitForNonExistence(timeout: 8))
      XCTAssertFalse(second.exists)
      for file in files.prefix(2) {
        let bytes = try await api.api(
          "resources/download", query: ["source": "Files", "file": root + "/To/" + file])
        XCTAssertEqual(bytes, Data(file.utf8))
      }
    }
    let last = find("entry-39.txt", app), dock = find("finderDock", app)
    let start = app.coordinate(withNormalizedOffset: CGVector(dx: 0.82, dy: 0.75))
    let end = app.coordinate(withNormalizedOffset: CGVector(dx: 0.82, dy: 0.31))
    for _ in 0..<12 {
      if last.exists && last.isHittable && last.frame.maxY <= dock.frame.minY { break }
      start.press(forDuration: 0.05, thenDragTo: end)
    }
    XCTAssertTrue(last.isHittable)
    XCTAssertLessThanOrEqual(last.frame.maxY, dock.frame.minY + 1)
    last.tap()
    if pad { XCTAssertTrue(last.isSelected) } else { wait(find("previewText", app)) }
  }
}
