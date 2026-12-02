import SwiftUI
import UniformTypeIdentifiers

struct NativeCopyTarget: Codable, Hashable {
  let fromSource: String, fromPath: String, toSource: String, toPath: String
  init(_ file: FinderItem, to target: FolderAddress) {
    fromSource = file.address.source
    fromPath = file.address.path
    toSource = target.source
    toPath = target.path
  }
  var payload: [String: String] {
    ["fromSource": fromSource, "fromPath": fromPath, "toSource": toSource, "toPath": toPath]
  }
}
struct NativeTransferConflict: Decodable, Equatable {
  let token: String, source: String, path: String, targetKind: String
  let choices: [String]
}
struct NativeCopyJob: Decodable, Identifiable, Equatable {
  let conflict: NativeTransferConflict?, skipped: Int?
  let id: String, state: String, destination: String, name: String, current: String, reason: String
  let kind: String, code: Int?, ordinal: Int?, retryPath: String?, undoable: Bool?,
    received: Int64?, expected: Int64?
  let verb: String, icon: String, actions: [String], retrySource: String?
  var permanent: Bool { kind == "purge" || kind == "empty" }
  let count: Int, completed: Int, total: Int64, copied: Int64, known: Bool, restart: Bool,
    rate: Double, created: Int64, updated: Int64
  var active: Bool {
    ["queued", "preparing", "running", "pausing", "restarting", "cancelling"].contains(state)
  }
  var terminal: Bool { state == "completed" || state == "cancelled" }
  var fraction: Double {
    if kind == "upload", state == "waiting", let expected, expected > 0 {
      return min(1, Double(received ?? 0) / Double(expected))
    }
    return total > 0 ? min(1, Double(copied) / Double(total)) : (state == "completed" ? 1 : 0)
  }
  var title: String {
    if state == "waitingJob" { return "等候移至回收筒的工作完成" }
    let subject = count == 1 ? "「" + name + "」" : "\(count) 個項目"
    if kind != "copy" {
      return (permanent ? verb + "（無法還原）" : verb) + " · " + subject
        + (state == "completed" ? "（已完成）" : state == "cancelled" ? "（已停止）" : "")
    }
    switch state {
    case "completed":
      return (skipped ?? 0) > 0 ? "複製工作已完成" : "已將 " + subject + "複製到「" + destination + "」"
    case "cancelled": return "已取消複製 " + subject
    case "failed": return "複製 " + subject + "時中斷"
    default: return "正在將 " + subject + "複製到「" + destination + "」"
    }
  }
  static func bytes(_ value: Int64) -> String {
    let units = ["byte", "KB", "MB", "GB", "TB"]
    var amount = Double(value)
    var index = 0
    while amount >= 1000, index < units.count - 1 {
      amount /= 1000
      index += 1
    }
    return amount.formatted(.number.precision(.fractionLength(0...2))) + " " + units[index]
  }
  var detail: String {
    if kind != "copy" {
      let note =
        [
          "queued": "等候處理", "preparing": "準備中", "running": "處理中", "waiting": "等候裝置傳送",
          "waitingJob": "等候上一份工作",
          "pausing": "正在暫停", "paused": "已暫停", "cancelling": "正在停止", "cancelled": "已停止",
          "failed": "工作中斷", "completed": "已完成",
        ][state] ?? state
      let amount =
        kind == "upload" && state == "waiting"
        ? Self.bytes(received ?? 0) + " / " + Self.bytes(expected ?? 0)
        : "\(completed) / \(count) 個項目"
      return (actions.contains("retarget") ? "需要決定" : note) + " · " + amount
        + (state == "running" && !current.isEmpty ? " · " + current : "")
    }
    let size = known ? Self.bytes(copied) + " / " + Self.bytes(total) : ""
    let labels = [
      "queued": "等候複製", "preparing": "正在計算項目大小", "pausing": "正在暫停", "paused": "已暫停",
      "restarting": "正在重新準備", "failed": "已保存", "cancelling": "正在取消", "cancelled": "已取消",
      "completed": "已完成",
    ]
    if state == "running", rate > 0, total > copied {
      let seconds = max(1, Int(ceil(Double(total - copied) / rate)))
      let time =
        seconds < 60
        ? "\(seconds) 秒" : seconds < 3600 ? "\((seconds+59)/60) 分鐘" : "\((seconds+3599)/3600) 小時"
      return size + " – 約 " + time
    }
    return [labels[state], size.isEmpty ? nil : size].compactMap { $0 }.joined(separator: " · ")
  }
}
@MainActor @Observable final class NativeCopies {
  private final class LocalDeletion {
    let submission: Task<NativeCopyJob, Error>
    let restoreRequest = UUID().uuidString
    var jobID: String?
    var reserved = false
    init(_ submission: Task<NativeCopyJob, Error>) { self.submission = submission }
  }
  let client: FinderClient
  var jobs: [NativeCopyJob] = []
  var expanded = false
  var connection = ""
  var wake = 0
  var completionRevision = 0
  private var generation = 0
  private var hidden = false
  private var requests: [Data: String] = [:]
  @ObservationIgnored private var deletions: [LocalDeletion] = []
  @ObservationIgnored private var previousUndo: Task<NativeCopyJob?, Never>?
  private let sessionID: UUID
  init(_ client: FinderClient) {
    self.client = client
    sessionID = client.sessionGeneration
  }

  func send(_ route: String, method: String = "GET", query: [String: String] = [:],
            json: Any? = nil, bytes: Data? = nil) async throws -> Data {
    try Task.checkCancellation()
    guard client.sessionGeneration == sessionID else { throw CancellationError() }
    let result = try await client.send(route, method: method, query: query, json: json, bytes: bytes)
    try Task.checkCancellation()
    guard client.sessionGeneration == sessionID else { throw CancellationError() }
    return result
  }
  private func apply(_ next: [NativeCopyJob]) {
    let old = Dictionary(uniqueKeysWithValues: jobs.map { ($0.id, $0) })
    if next.contains(where: { j in
      guard let before = old[j.id] else { return j.completed > 0 }
      return j.completed > before.completed
        || (j.state == "completed" && before.state != "completed")
    }) {
      completionRevision += 1
    }
    jobs = next
  }
  private func merge(_ job: NativeCopyJob) {
    generation += 1
    apply(([job] + jobs.filter { $0.id != job.id }).sorted { $0.created > $1.created })
    wake += 1
  }
  func monitor() async {
    while !Task.isCancelled && client.sessionGeneration == sessionID {
      let epoch = generation
      do {
        let data = try await send("finder/jobs")
        try Task.checkCancellation()
        if generation == epoch {
          let jobs = try JSONDecoder().decode([NativeCopyJob].self, from: data)
          let previousRevision = completionRevision
          apply(jobs)
          if !connection.isEmpty && completionRevision == previousRevision {
            completionRevision += 1
          }
          connection = ""
        }
      } catch {
        if Task.isCancelled { return }
        connection = "未能連接伺服器，正在重新讀取工作進度。"
      }
      do {
        try await Task.sleep(
          for: jobs.contains(where: { $0.active || $0.state == "waiting" || $0.state == "waitingJob" })
            ? .milliseconds(350) : expanded ? .seconds(1) : .seconds(8))
      } catch { return }
    }
  }
  func enqueue(_ items: [NativeCopyTarget]) async throws {
    _ = try await submit("copy", items.map(\.payload))
  }
  func moveToTrash(_ files: [FinderItem], report: @escaping (Error) -> Void) {
    let targets = files.map { ["fromSource": $0.address.source, "fromPath": $0.address.path] }
    let entry = LocalDeletion(Task { try await submit("trash", targets) })
    // Record the gesture before yielding. The next key can arrive before the POST returns.
    if UIDevice.current.userInterfaceIdiom == .pad { deletions.append(entry) }
    Task {
      do { entry.jobID = try await entry.submission.value.id }
      catch {
        deletions.removeAll { $0 === entry }
        report(error)
      }
    }
  }
  func undoLastDeletion(report: @escaping (Error) -> Void) {
    guard let entry = deletions.last(where: { !$0.reserved }) else { return }
    entry.reserved = true
    let previous = previousUndo
    previousUndo = Task {
      // A preceding restore can recreate the directory needed by the next one.
      if let prior = await previous?.value, !prior.terminal { try? await waitForJob(prior) }
      guard let parent = try? await entry.submission.value else { return nil }
      do {
        return try await restoreDeletion(parent, request: entry.restoreRequest)
      } catch {
        entry.reserved = false
        report(error)
        return nil
      }
    }
  }
  private func restoreDeletion(_ parent: NativeCopyJob, request: String) async throws -> NativeCopyJob {
    let data = try await send(
      "finder/jobs/" + parent.id + "/undo", method: "POST", json: ["requestId": request])
    let restore = try JSONDecoder().decode(NativeCopyJob.self, from: data)
    deletions.removeAll { $0.jobID == parent.id || $0.restoreRequest == request }
    present(restore)
    return restore
  }
  @discardableResult func submit(
    _ kind: String, _ items: [[String: Any]], options: [String: Any] = [:]
  ) async throws -> NativeCopyJob {
    var body = options
    body["kind"] = kind
    body["items"] = items
    let key = try JSONSerialization.data(withJSONObject: body, options: .sortedKeys)
    let id = options["requestId"] as? String ?? requests[key] ?? UUID().uuidString
    requests[key] = id
    body["requestId"] = id
    // A new local edit becomes the latest operation. A shortcut must never undo an
    // unrelated earlier deletion in its place. Jobs observed from other devices do not count.
    let precedingDeletions: Set<String> = kind == "trash" ? [] : Set(deletions.map(\.restoreRequest))
    let data = try await send("finder/jobs", method: "POST", json: body)
    let job = try JSONDecoder().decode(NativeCopyJob.self, from: data)
    requests[key] = nil
    if !precedingDeletions.isEmpty {
      deletions.removeAll { precedingDeletions.contains($0.restoreRequest) }
    }
    present(job)
    return job
  }
  private func present(_ job: NativeCopyJob) {
    hidden = false
    merge(job)
    Task { [weak self] in
      try? await Task.sleep(for: .milliseconds(600))
      guard let self, client.sessionGeneration == sessionID, !hidden, let current = jobs.first(where: { $0.id == job.id }),
        !current.terminal
      else { return }
      expanded = true
    }
  }
  func waitForJob(_ job: NativeCopyJob) async throws {
    var current = job
    while current.active || current.state == "waitingJob" {
      try await Task.sleep(for: current.state == "waitingJob" ? .milliseconds(350) : .milliseconds(100))
      let data = try await send("finder/jobs/" + job.id)
      current = try JSONDecoder().decode(NativeCopyJob.self, from: data)
    }
    if current.state != "completed" {
      throw ServiceError(
        status: current.code ?? 409, message: current.reason.isEmpty ? "工作已暫停或停止。" : current.reason)
    }
  }
  func control(_ job: NativeCopyJob, _ action: String, payload: [String: Any]? = nil) async throws {
    if action == "undo" {
      var request = deletions.last { $0.jobID == job.id }?.restoreRequest
      if request == nil {
        // Polling can reveal the parent before its POST returns to this window.
        for entry in deletions where entry.jobID == nil {
          if let receipt = try? await entry.submission.value, receipt.id == job.id {
            request = entry.restoreRequest
            break
          }
        }
      }
      let fallback = payload?["requestId"] as? String ?? UUID().uuidString
      _ = try await restoreDeletion(job, request: request ?? fallback)
      return
    }
    let data = try await send(
      "finder/jobs/" + job.id + "/" + action, method: "POST", json: payload)
    if action == "dismiss" {
      deletions.removeAll { $0.jobID == job.id }
      generation += 1
      apply(jobs.filter { $0.id != job.id })
      wake += 1
    } else {
      merge(try JSONDecoder().decode(NativeCopyJob.self, from: data))
    }
  }
  func hide() {
    hidden = true
    expanded = false
  }
  func show() {
    expanded = true
    wake += 1
  }
}
struct NativeCopyButton: View {
  @Environment(FinderWorkspace.self) private var work
  var body: some View {
    let copies = work.copies
    let job =
      copies.jobs.first { $0.state == "failed" }
      ?? copies.jobs.first { $0.active || $0.state == "paused" }
    Button {
      copies.show()
    } label: {
      ZStack {
        Circle().stroke(.secondary.opacity(0.35), lineWidth: 2)
        if let job {
          Circle().trim(from: 0, to: job.fraction).stroke(
            job.state == "failed" ? Color.orange : Color.accentColor,
            style: StrokeStyle(lineWidth: 2.5, lineCap: .round)
          ).rotationEffect(.degrees(-90))
        }
        Image(
          systemName: job?.state == "failed"
            ? "exclamationmark" : job?.state == "paused" ? "pause.fill" : "doc.on.doc"
        ).font(.system(size: 10, weight: .semibold))
      }.frame(width: 22, height: 22).frame(minWidth: 44, minHeight: 44)
    }.accessibilityLabel("檔案工作")
      .accessibilityValue(job.map { $0.title + "，" + $0.detail } ?? "")
      .accessibilityIdentifier("copyProgressButton")
  }
}
struct CopyPresentation: ViewModifier {
  @Environment(\.scenePhase) private var phase
  @Bindable var copies: NativeCopies
  let changed: () -> Void
  private var isPad: Bool { UIDevice.current.userInterfaceIdiom == .pad }
  func body(content: Content) -> some View {
    content
      .overlay(alignment: .top) {
        if isPad && copies.expanded {
          CopyProgressPanel(copies: copies, compact: false).frame(maxWidth: 570)
            .padding(.horizontal, 12).padding(.top, 60)
        }
      }
      .sheet(
        isPresented: Binding(get: { !isPad && copies.expanded }, set: { if !$0 { copies.hide() } })
      ) {
        NavigationStack {
          CopyProgressPanel(copies: copies, compact: true)
            .navigationTitle("檔案工作").navigationBarTitleDisplayMode(.inline)
            .toolbar {
              ToolbarItem(placement: .confirmationAction) {
                Button("收起") { copies.hide() }.accessibilityIdentifier("hideCopyProgress")
              }
            }
        }
        .presentationDetents([.medium, .large]).presentationDragIndicator(.visible)
      }
      .task(id: "\(phase == .active)-\(copies.wake)") {
        if phase == .active { await copies.monitor() }
      }
      .onChange(of: copies.completionRevision) { _, _ in changed() }
  }
}
private struct CopyProgressPanel: View {
  @Bindable var copies: NativeCopies
  let compact: Bool
  @Environment(\.colorScheme) private var colorScheme
  var body: some View {
    let rows = copies.jobs.sorted { a, b in
      a.terminal == b.terminal ? a.created > b.created : !a.terminal
    }
    VStack(alignment: .leading, spacing: 0) {
      if !compact {
        HStack(spacing: 12) {
          Button {
            copies.hide()
          } label: {
            Circle().fill(Color(red: 1, green: 0.38, blue: 0.35)).frame(width: 15, height: 15)
          }.accessibilityLabel("關閉進度窗並在背景繼續")
          Button {
            copies.hide()
          } label: {
            Circle().fill(.yellow).frame(width: 15, height: 15)
          }.accessibilityLabel("縮小檔案工作窗").keyboardShortcut(.cancelAction)
          Circle().fill(.secondary.opacity(0.3)).frame(width: 15, height: 15)
          Spacer()
        }.buttonStyle(.plain).padding(.horizontal, 15).frame(height: 37)
      }
      if !copies.connection.isEmpty { Text(copies.connection).font(.footnote).padding(.horizontal) }
      if rows.isEmpty {
        Text("目前沒有檔案工作").font(.subheadline).foregroundStyle(.secondary).padding()
      } else if rows.count == 1 && !(compact && rows[0].conflict != nil) {
        CopyProgressRow(job: rows[0], copies: copies, compact: compact)
      } else {
        ScrollView {
          VStack(spacing: 0) {
            ForEach(rows) { job in
              CopyProgressRow(job: job, copies: copies, compact: compact)
              Divider()
            }
          }
        }.frame(maxHeight: compact ? .infinity : 360)
      }
      if compact { Spacer(minLength: 0) }
    }.frame(maxWidth: .infinity, alignment: .leading)
      .background {
        if !compact {
          RoundedRectangle(cornerRadius: 19).fill(
            Color(uiColor: colorScheme == .dark ? .secondarySystemBackground : .systemBackground)
          )
          .shadow(color: .black.opacity(0.24), radius: 15, y: 8)
        }
      }
      .overlay {
        if !compact {
          RoundedRectangle(cornerRadius: 19).strokeBorder(.primary.opacity(0.15)).allowsHitTesting(
            false)
        }
      }
  }
}
private struct ConflictOptions: View {
  let conflict: NativeTransferConflict
  let resolve: (String, Bool) -> Void
  @State private var applyAll = false
  var body: some View {
    VStack(alignment: .leading, spacing: 7) {
      Text(conflict.source + conflict.path).font(.footnote).lineLimit(3)
      Toggle("套用至這份工作餘下的同類衝突", isOn: $applyAll).font(.footnote)
      if conflict.choices.contains("merge") {
        Text("合併會保留目的地獨有項目，並逐層處理同名檔案。").font(.caption).foregroundStyle(.secondary)
      }
      if conflict.choices.contains("replace") {
        Text(conflict.targetKind == "directory" ? "取代會將目的地整個資料夾及其內容移至回收筒。" : "取代會將目的地原有項目移至回收筒。")
          .font(.caption).foregroundStyle(.secondary)
      }
      LazyVGrid(columns: [GridItem(.adaptive(minimum: 104))], alignment: .leading) {
        ForEach(conflict.choices, id: \.self) { choice in
          let name =
            [
              "merge": "合併資料夾", "keepBoth": "保留兩者", "skip": "略過",
              "replace": conflict.targetKind == "directory" ? "取代整個資料夾" : "取代檔案",
            ][choice] ?? choice
          Button(name, role: choice == "replace" ? .destructive : nil) { resolve(choice, applyAll) }
            .buttonStyle(.bordered).accessibilityIdentifier("collision-" + choice)
        }
      }
    }
  }
}
private struct CopyProgressRow: View {
  let job: NativeCopyJob
  let copies: NativeCopies
  let compact: Bool
  @State private var confirm = false
  @State private var pending = false
  @State private var error = ""
  @State private var newPath: String?
  @State private var pickingInput = false
  @State private var showingItems = false
  @State private var pickingRestoreFolder = false
  private func act(_ action: String, payload: [String: Any]? = nil) {
    guard !pending else { return }
    pending = true
    error = ""
    Task {
      defer { pending = false }
      do {
        try await copies.control(job, action, payload: payload)
        newPath = nil
      } catch { self.error = error.localizedDescription }
    }
  }
  private var canPause: Bool { job.actions.contains("pause") }
  var body: some View {
    HStack(alignment: .top, spacing: compact ? 10 : 16) {
      Image("File-" + job.icon).resizable().scaledToFit().frame(
        width: compact ? 32 : 40, height: 44
      )
      .padding(.top, 5).accessibilityHidden(true)
      VStack(alignment: .leading, spacing: 5) {
        Text(job.title).foregroundStyle(job.permanent ? Color.red : Color.primary).font(
          .body.weight(.medium)
        ).fixedSize(horizontal: false, vertical: true)
        HStack(spacing: 8) {
          if job.known {
            ProgressView(value: job.fraction).progressViewStyle(.linear).tint(
              job.permanent
                ? .red
                : job.state == "failed" ? .orange : job.state == "paused" ? .gray : .accentColor
            ).accessibilityLabel("已複製容量")
          } else {
            ProgressView().controlSize(.small)
            Spacer()
          }
          if !compact { controls }
        }
        Text(job.detail + ((job.skipped ?? 0) > 0 ? " · 已略過 \(job.skipped ?? 0) 項" : "")).font(
          .subheadline.monospacedDigit()
        ).foregroundStyle(.secondary)
          .accessibilityIdentifier("copyBytes")
        if !job.reason.isEmpty {
          Text(
            (job.state == "failed" && !job.current.isEmpty ? job.current + " · " : "") + job.reason
          )
          .font(.footnote).frame(maxWidth: .infinity, alignment: .leading).padding(7).background(
            .orange.opacity(0.1), in: RoundedRectangle(cornerRadius: 7))
        }
        if let conflict = job.conflict {
          ConflictOptions(conflict: conflict) { choice, all in
            act("resolve", payload: ["token": conflict.token, "choice": choice, "applyAll": all])
          }.id(conflict.token)
        }
        if job.state == "failed" {
          Button(job.kind != "copy" ? "重試未完成項目" : job.restart ? "重新複製未完成項目" : "從已保存位置繼續") {
            act(job.restart ? "restart" : "resume")
          }
          .buttonStyle(.borderedProminent)
        }
        if job.actions.contains("retarget") {
          if newPath != nil {
            TextField("完整還原路徑", text: Binding(get: { newPath ?? "" }, set: { newPath = $0 }))
              .textInputAutocapitalization(.never).autocorrectionDisabled()
            Button("選擇資料夾…") { pickingRestoreFolder = true }
              .sheet(isPresented: $pickingRestoreFolder) {
                let source = job.retrySource ?? ""
                DestinationPicker(
                  title: "還原到資料夾", sources: [source],
                  initial: FolderAddress(source: source, path: "/")
                ) { folder in
                  newPath =
                    folder.child(
                      ((newPath ?? job.retryPath ?? job.name) as NSString).lastPathComponent
                    ).path
                }.environment(copies.client)
              }
            Button("還原到此位置") {
              act("retarget", payload: ["ordinal": job.ordinal ?? 0, "destination": newPath ?? ""])
            }
          } else {
            Button("更改還原名稱或位置") { newPath = job.retryPath ?? "/" }
          }
        }
        if job.actions.contains("undo") {
          Button {
            act("undo", payload: ["requestId": UUID().uuidString])
          } label: {
            Text("還原已移至回收筒的項目").frame(minHeight: compact ? 36 : 26).contentShape(Rectangle())
          }.buttonStyle(.bordered).accessibilityIdentifier("undoJob-" + job.id)
        }
        if job.actions.contains("input") {
          Button("選擇原檔續傳") { pickingInput = true }.fileImporter(
            isPresented: $pickingInput, allowedContentTypes: [.item], allowsMultipleSelection: true
          ) { result in
            Task {
              do { try await copies.supplyInputs(job.id, urls: result.get()) } catch {
                self.error = error.localizedDescription
              }
            }
          }
        }
        if compact {
          ViewThatFits(in: .horizontal) {
            HStack { controls }
            VStack(alignment: .leading) { controls }
          }
        }
        if job.count > 1 {
          Button("檢視項目") { showingItems = true }.font(.footnote).sheet(isPresented: $showingItems) {
            JobItemsSheet(job: job, copies: copies)
          }
        }
        if !error.isEmpty { Text(error).font(.footnote).foregroundStyle(.red) }
      }
    }.padding(.horizontal, compact ? 18 : 22).padding(.top, compact ? 14 : 3).padding(.bottom, 14)
      .accessibilityElement(children: .contain)
      .accessibilityIdentifier("copyRow-" + job.id)
      .disabled(pending)
      .confirmationDialog(
        job.kind == "copy" ? "取消未完成的複製？" : "停止餘下項目？", isPresented: $confirm,
        titleVisibility: .visible
      ) {
        Button(job.kind == "copy" ? "確定取消" : "確定停止", role: .destructive) { act("cancel") }
        Button("返回", role: .cancel) {}
      } message: {
        Text(
          job.kind != "copy"
            ? (job.permanent ? "只停止餘下項目，已永久清理的項目無法還原。" : "已執行的動作會保留。")
            : job.completed > 0 ? "已完成的 \(job.completed) 個項目會保留。" : "已保存的暫存資料會清除。")
      }
  }
  @ViewBuilder private var controls: some View {
    if canPause {
      button(job.kind == "copy" ? "暫停複製" : "暫停工作", "pause.circle.fill") { act("pause") }
    }
    if job.state == "paused" {
      button(job.kind == "copy" ? "繼續複製" : "繼續工作", "play.circle.fill") { act("resume") }
    }
    if job.actions.contains("cancel") {
      button(job.kind == "copy" ? "取消複製" : "停止餘下項目", "xmark.circle.fill") { confirm = true }
    }
    if job.terminal { button("清除此工作紀錄", "checkmark.circle") { act("dismiss") } }
  }
  private func button(_ title: String, _ image: String, action: @escaping () -> Void) -> some View {
    Button(action: action) {
      if compact {
        Label(title, systemImage: image).font(.subheadline).frame(minHeight: 44)
      } else {
        Image(systemName: image).foregroundStyle(.secondary).frame(minWidth: 23, minHeight: 23)
      }
    }
    .buttonStyle(.plain).accessibilityLabel(title)
  }
}

private struct JobItemsSheet: View {
  struct Item: Decodable, Identifiable {
    let ordinal: Int, source: String, path: String, state: String
    var id: Int { ordinal }
  }
  struct Page: Decodable { let items: [Item], next: Int? }
  let job: NativeCopyJob
  let copies: NativeCopies
  @Environment(\.dismiss) private var dismiss
  @State private var first = 0
  @State private var page = Page(items: [], next: nil)
  @State private var error = ""
  private let labels = [
    "skipped": "已略過", "merged": "已合併", "queued": "等候", "running": "處理中", "preparing": "準備中",
    "waiting": "等候傳送", "paused": "已暫停",
    "pausing": "正在暫停", "failed": "中斷", "completed": "已完成", "cancelled": "已停止", "cancelling": "正在停止",
  ]
  var body: some View {
    NavigationStack {
      List {
        if !error.isEmpty { Text(error).foregroundStyle(.red) }
        ForEach(page.items) { item in
          VStack(alignment: .leading) {
            Text(item.source + item.path)
            Text(labels[item.state] ?? item.state).font(.caption).foregroundStyle(.secondary)
          }
        }
        if first > 0 { Button("上一頁") { first = max(0, first - 100) } }
        if let next = page.next { Button("下一頁") { first = next } }
      }.navigationTitle("工作項目").navigationBarTitleDisplayMode(.inline)
        .toolbar { ToolbarItem(placement: .confirmationAction) { Button("完成") { dismiss() } } }
        .task(id: "\(first)-\(job.completed)-\(job.state)") {
          do {
            let data = try await copies.send(
              "finder/jobs/" + job.id + "/items", query: ["first": String(first)])
            try Task.checkCancellation()
            page = try JSONDecoder().decode(Page.self, from: data)
            error = ""
          } catch { if !Task.isCancelled { self.error = error.localizedDescription } }
        }
    }
  }
}
