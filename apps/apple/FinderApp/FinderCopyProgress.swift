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
  let verb: String?, actions: [String], retrySource: String?
  var permanent: Bool { kind == "purge" || kind == "empty" }
  let count: Int, completed: Int, total: Int64, copied: Int64, known: Bool, restart: Bool,
    created: Int64, updated: Int64
  let rate: Double?
  var active: Bool {
    ["queued", "preparing", "running", "pausing", "restarting", "cancelling"].contains(state)
  }
  var terminal: Bool { state == "completed" || state == "cancelled" }
  var uploadReceiving: Bool { kind == "upload" && state == "waiting" }
  var progress: Double? {
    if state == "completed" { return 1 }
    if uploadReceiving, let expected { return expected > 0 ? fraction : 0 }
    if uploadReceiving { return nil }
    if transfersBytes { return byteCapacityKnown ? fraction : nil }
    return count > 0 ? max(0, min(1, Double(completed) / Double(count))) : 0
  }
  var fraction: Double {
    if kind == "upload", state == "waiting", let expected, expected > 0 {
      return max(0, min(1, Double(received ?? 0) / Double(expected)))
    }
    return total > 0 ? max(0, min(1, Double(copied) / Double(total))) : (state == "completed" ? 1 : 0)
  }
  private var actionVerb: String {
    if let verb, !verb.isEmpty { return verb }
    switch kind {
    case "copy": return "複製"
    case "move": return "搬移"
    case "upload": return "上傳"
    default: return "檔案工作"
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
    if let remainingTime { return size + " – " + remainingTime }
    return [labels[state], size.isEmpty ? nil : size].compactMap { $0 }.joined(separator: " · ")
  }

  private var remainingTime: String? {
    guard state == "running", known, let rate, rate > 0, total > copied else { return nil }
    let estimate = ceil((Double(total) - Double(copied)) / rate)
    guard estimate.isFinite, estimate < Double(Int.max - 3599) else { return nil }
    let seconds = max(1, Int(estimate))
    if seconds < 60 { return "約 \(seconds) 秒" }
    if seconds < 3600 { return "約 \((seconds + 59) / 60) 分鐘" }
    return "約 \((seconds + 3599) / 3600) 小時"
  }
}

private extension NativeCopyJob {
  var panelTitle: String {
    let subject = count == 1 && !name.isEmpty ? "「\(name)」" : "\(count) 個項目"
    let action = permanent ? actionVerb + "（無法還原）" : actionVerb
    return "\(action) \(subject)"
  }

  var panelStatus: String {
    if conflict != nil || actions.contains("retarget") { return "需要決定" }
    switch state {
    case "queued": return "等候處理"
    case "preparing": return "準備中"
    case "running": return progress == nil ? "計算大小中" : "傳輸中"
    case "waiting": return "等候裝置傳送"
    case "waitingJob": return "等候移至回收筒的工作完成"
    case "restarting": return "正在重新準備"
    case "pausing": return "正在暫停"
    case "paused": return "已暫停"
    case "cancelling": return "正在停止"
    case "cancelled": return "已停止"
    case "failed": return "工作中斷"
    case "completed": return "已完成"
    default: return state
    }
  }

  var percentage: String? {
    progress?.formatted(.percent.precision(.fractionLength(0)))
  }

  var speed: String? {
    guard state == "running", transfersBytes else { return nil }
    guard let rate, rate.isFinite, rate >= 0 else { return "— MB/s" }
    return (rate / 1_000_000).formatted(.number.precision(.fractionLength(1))) + " MB/s"
  }

  var capacity: String {
    guard transfersBytes else { return "\(completed) / \(count) 個項目" }
    guard byteCapacityKnown else { return "總容量待定" }
    let actual = uploadReceiving ? received ?? 0 : copied
    let limit = uploadReceiving ? expected ?? 0 : total
    return Self.megabytes(actual) + " / " + Self.megabytes(limit)
  }

  var transfersBytes: Bool {
    if kind == "copy" || uploadReceiving { return true }
    guard kind == "move" || kind == "upload" else { return false }
    if let rate, rate > 0 { return true }
    // Count-only command workers can leave byte fields empty or use item totals in them.
    guard total > 0 || copied > 0 else { return false }
    return !(known && total == Int64(count) && copied == Int64(completed))
  }

  private var byteCapacityKnown: Bool {
    if uploadReceiving { return expected != nil }
    return known || (state == "completed" && total > 0)
  }

  private static func megabytes(_ bytes: Int64) -> String {
    (Double(bytes) / 1_000_000)
      .formatted(.number.grouping(.never).precision(.fractionLength(0...6))) + " MB"
  }

  var spokenProgress: String {
    [panelTitle, panelStatus, percentage, speed.map { "傳輸速度 " + $0 }]
      .compactMap { $0 }.joined(separator: "，")
  }

  var panelSymbol: String {
    switch kind {
    case "copy": "doc.on.doc"
    case "move", "mkdir", "pin", "unpin", "shortcut": "folder"
    case "trash", "empty", "purge": "trash"
    case "restore": "arrow.uturn.backward"
    case "upload": "arrow.up.doc"
    case "archive", "extract": "doc.zipper"
    case "rename": "pencil"
    case "tag": "tag"
    default: "doc"
    }
  }

  var needsAttention: Bool {
    state == "failed" || !reason.isEmpty || conflict != nil
      || actions.contains("input") || actions.contains("retarget")
  }

  var moreSummary: String {
    [remainingTime, (skipped ?? 0) > 0 ? "已略過 \(skipped ?? 0) 項" : nil]
      .compactMap { $0 }.joined(separator: " · ")
  }
}

private enum PadCopyStyle {
  static let accent = Color(red: 0.36, green: 0.69, blue: 1)
  static let width: CGFloat = 654

  static func tint(_ job: NativeCopyJob) -> Color {
    if job.permanent { return .red }
    if job.state == "failed" || job.conflict != nil { return .orange }
    if job.state == "paused" { return Color(white: 0.60) }
    return accent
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
  var orderedJobs: [NativeCopyJob] {
    jobs.sorted {
      if $0.terminal != $1.terminal { return !$0.terminal }
      return $0.created == $1.created ? $0.id < $1.id : $0.created > $1.created
    }
  }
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
  var pad = false
  @Environment(FinderWorkspace.self) private var work

  var body: some View {
    if pad {
      progressButton
    } else {
      progressButton.buttonStyle(.plain)
    }
  }

  private var progressButton: some View {
    let copies = work.copies
    let jobs = copies.orderedJobs.filter { !$0.terminal }
    return Button {
      if copies.expanded { copies.hide() } else { copies.show() }
    } label: {
      ZStack {
        ForEach(Array(jobs.prefix(2).enumerated()), id: \.element.id) { index, job in
          let size: CGFloat = index == 0 ? 36 : 27
          ZStack {
            Circle().stroke(PadCopyStyle.accent.opacity(0.22), lineWidth: 2)
            if let progress = job.progress {
              Circle().trim(from: 0, to: progress)
                .stroke(
                  job.state == "paused" ? .gray : PadCopyStyle.tint(job).opacity(index == 0 ? 1 : 0.72),
                  style: StrokeStyle(lineWidth: 2.5, lineCap: .round)
                ).rotationEffect(.degrees(-90))
            }
          }.frame(width: size, height: size)
        }
        Text(jobs.count, format: .number)
          .font(.system(.caption, design: .monospaced, weight: .semibold))
      }
      .accessibilityHidden(true)
      .frame(width: pad ? 54 : 44, height: 44).contentShape(Rectangle())
    }
    .accessibilityLabel(copies.expanded ? "收起檔案工作" : "顯示檔案工作")
    .accessibilityValue((["\(jobs.count) 項工作"] + jobs.map(\.spokenProgress)).joined(separator: "。"))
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
      .sheet(
        isPresented: Binding(get: { !isPad && copies.expanded }, set: { if !$0 { copies.hide() } })
      ) {
        NavigationStack {
          PhoneCopyProgressPanel(copies: copies)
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

struct CopyProgressPanel: View {
  @Environment(FinderWorkspace.self) private var work
  @Environment(\.colorScheme) private var colorScheme
  @State private var showsHistory = false

  var body: some View {
    let copies = work.copies
    let jobs = copies.orderedJobs
    let unresolved = jobs.filter { !$0.terminal }
    let history = jobs.filter(\.terminal)
    VStack(spacing: 14) {
      HStack(spacing: 11) {
        Image(systemName: "arrow.left.arrow.right")
          .font(.system(size: 18, weight: .semibold)).foregroundStyle(PadCopyStyle.accent)
          .frame(width: 40, height: 40)
          .background(PadCopyStyle.accent.opacity(0.13), in: RoundedRectangle(cornerRadius: 12))
          .accessibilityHidden(true)
        VStack(alignment: .leading, spacing: 2) {
          Text("檔案工作").font(.title3.weight(.semibold))
            .accessibilityAddTraits(.isHeader).accessibilityIdentifier("transfer-title")
          Text("\(unresolved.count) 項工作").font(.subheadline).foregroundStyle(.secondary)
        }
        Spacer(minLength: 8)
        if !history.isEmpty {
          CopyHistoryButton(count: history.count, showsHistory: $showsHistory)
        }
        Button(action: copies.hide) {
          Image(systemName: "xmark")
            .font(.system(size: 14, weight: .semibold)).foregroundStyle(.secondary)
            .frame(width: 34, height: 34).background(.primary.opacity(0.07), in: Circle())
            .frame(width: 44, height: 44).contentShape(Rectangle())
        }
        .buttonStyle(.plain).keyboardShortcut(.cancelAction)
        .accessibilityLabel("收起檔案工作面板").accessibilityIdentifier("transfer-close")
      }
      .padding(.horizontal, 16)

      if !copies.connection.isEmpty {
        Text(copies.connection).font(.footnote).padding(.horizontal)
          .frame(maxWidth: .infinity, alignment: .leading)
      }
      if jobs.isEmpty {
        Text("目前沒有檔案工作").font(.subheadline).foregroundStyle(.secondary)
          .frame(maxWidth: .infinity, alignment: .leading).padding(.horizontal, 16)
      } else {
        LazyVStack(spacing: 8) {
          ForEach(showsHistory ? jobs : unresolved) { job in
            CopyProgressRow(job: job, copies: copies, compact: false)
          }
        }.padding(.horizontal, 12)
      }
    }
    .padding(.vertical, 14)
    .frame(maxWidth: PadCopyStyle.width)
    .background {
      RoundedRectangle(cornerRadius: 22)
        .fill(colorScheme == .dark ? Color(white: 0.185) : Color(uiColor: .systemBackground))
        .shadow(color: .black.opacity(0.32), radius: 16, y: 7)
    }
    .overlay {
      RoundedRectangle(cornerRadius: 22).strokeBorder(PadCopyStyle.accent.opacity(0.19))
        .allowsHitTesting(false)
    }
    .accessibilityElement(children: .contain).accessibilityIdentifier("transfer-panel")
  }
}

// The column, gallery and Trash panes keep their own scroll views.
struct FixedCopyProgressInset: ViewModifier {
  @Environment(FinderWorkspace.self) private var work

  func body(content: Content) -> some View {
    GeometryReader { geometry in
      VStack(spacing: 0) {
        if work.copies.expanded {
          ViewThatFits(in: .vertical) {
            panel.fixedSize(horizontal: false, vertical: true)
            ScrollView { panel }
          }.frame(maxHeight: geometry.size.height * 0.6, alignment: .top)
        }
        content.frame(maxWidth: .infinity, maxHeight: .infinity)
      }
    }
  }

  private var panel: some View {
    CopyProgressPanel().frame(maxWidth: .infinity).padding(PadChrome.paneInset)
  }
}

private struct PhoneCopyProgressPanel: View {
  let copies: NativeCopies
  @State private var showsHistory = false

  var body: some View {
    let jobs = copies.orderedJobs
    let unresolved = jobs.filter { !$0.terminal }
    let historyCount = jobs.count - unresolved.count
    VStack(alignment: .leading, spacing: 8) {
      HStack {
        Text("\(unresolved.count) 項工作").font(.subheadline).foregroundStyle(.secondary)
          .accessibilityIdentifier("transfer-active-count")
        Spacer(minLength: 8)
        if historyCount > 0 {
          CopyHistoryButton(count: historyCount, showsHistory: $showsHistory)
        }
      }
      .frame(minHeight: 44)
      .padding(.horizontal, 16)

      if !copies.connection.isEmpty { Text(copies.connection).font(.footnote).padding(.horizontal) }
      ScrollView {
        LazyVStack(alignment: .leading, spacing: 8) {
          if jobs.isEmpty {
            Text("目前沒有檔案工作").font(.subheadline).foregroundStyle(.secondary)
          } else {
            ForEach(showsHistory ? jobs : unresolved) { job in
              CopyProgressRow(job: job, copies: copies, compact: true)
            }
          }
        }
        .padding(.horizontal, 12).padding(.bottom, 12)
      }
    }
    .frame(maxWidth: .infinity, alignment: .leading)
    .accessibilityElement(children: .contain).accessibilityIdentifier("transfer-panel")
  }
}

private struct CopyHistoryButton: View {
  let count: Int
  @Binding var showsHistory: Bool

  var body: some View {
    Button {
      showsHistory.toggle()
    } label: {
      Image(systemName: showsHistory ? "clock.arrow.circlepath" : "clock")
        .font(.system(size: 15, weight: .semibold))
        .foregroundStyle(showsHistory ? PadCopyStyle.accent : Color.secondary)
        .frame(width: 34, height: 34)
        .background(.primary.opacity(0.07), in: Circle())
        .frame(width: 44, height: 44).contentShape(Rectangle())
    }
    .buttonStyle(.plain)
    .accessibilityLabel(showsHistory ? "收起工作紀錄" : "顯示工作紀錄")
    .accessibilityValue("\(count) 項工作紀錄")
    .accessibilityIdentifier("transfer-history")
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
  @Environment(\.dynamicTypeSize) private var dynamicTypeSize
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
  @State private var detailsExpanded: Bool?
  private var canPause: Bool { job.actions.contains("pause") }
  private var canResume: Bool { job.state == "paused" && (compact || job.actions.contains("resume")) }
  private var expanded: Bool { detailsExpanded ?? job.needsAttention }
  private var tint: Color { PadCopyStyle.tint(job) }
  private var showDetails: Bool {
    job.terminal || job.count > 1 || job.needsAttention
      || job.actions.contains(where: { ["cancel", "undo", "dismiss"].contains($0) })
  }

  var body: some View {
    Group {
      if compact { phoneRow } else { padRow }
    }
      .accessibilityElement(children: .contain)
      .accessibilityIdentifier("copyRow-" + job.id)
      .disabled(pending)
      .onChange(of: job.needsAttention) { _, needsAttention in
        if needsAttention { detailsExpanded = nil }
      }
      .sheet(isPresented: $showingItems) { JobItemsSheet(job: job, copies: copies) }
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

  private var phoneRow: some View {
    VStack(alignment: .leading, spacing: 9) {
      if dynamicTypeSize.isAccessibilitySize {
        identity
        HStack(spacing: 8) {
          Spacer(minLength: 0)
          metrics
          pauseControl
        }
      } else {
        HStack(spacing: 8) {
          identity.layoutPriority(1)
          Spacer(minLength: 3)
          metrics
          pauseControl
        }
      }
      track
      attentionContent
      ViewThatFits(in: .horizontal) {
        HStack(spacing: 14) {
          secondaryControls
          itemButton
        }
        VStack(alignment: .leading) {
          secondaryControls
          itemButton
        }
      }
      if !error.isEmpty { Text(error).font(.footnote).foregroundStyle(.red) }
    }
    .padding(.horizontal, 14).padding(.vertical, 8)
    .background(.primary.opacity(0.035), in: RoundedRectangle(cornerRadius: 13))
  }

  private var padRow: some View {
    VStack(alignment: .leading, spacing: 9) {
      HStack(spacing: 8) {
        identity.layoutPriority(1)
        Spacer(minLength: 3)
        metrics
        pauseControl
      }
      track
      if expanded {
        Divider()
        VStack(alignment: .leading, spacing: 7) {
          if job.count > 0 {
            Text("\(job.completed) / \(job.count) 個項目").font(.caption)
              .foregroundStyle(.secondary)
          }
          if !job.moreSummary.isEmpty {
            Text(job.moreSummary).font(.caption).foregroundStyle(.secondary)
          }
          if !job.current.isEmpty && job.state != "failed" {
            Text(job.current).font(.caption).foregroundStyle(.secondary)
          }
          ViewThatFits(in: .horizontal) {
            HStack(spacing: 14) { secondaryControls }
            VStack(alignment: .leading) { secondaryControls }
          }
          attentionContent
          itemButton
        }
      }
      if !error.isEmpty { Text(error).font(.footnote).foregroundStyle(.red) }
    }
    .padding(.horizontal, 14).padding(.vertical, 8)
    .background(.primary.opacity(0.035), in: RoundedRectangle(cornerRadius: 13))
  }

  @ViewBuilder private var pauseControl: some View {
    if canPause || canResume {
      Button {
        act(canResume ? "resume" : "pause")
      } label: {
        Image(systemName: canResume ? "play.fill" : "pause.fill")
          .font(.system(size: 13, weight: .semibold)).foregroundStyle(.primary)
          .frame(width: 32, height: 32)
          .background(.primary.opacity(0.09), in: Circle())
          .frame(width: 44, height: 44).contentShape(Rectangle())
      }
      .buttonStyle(.plain)
      .accessibilityLabel(canResume ? resumeLabel : pauseLabel)
      .accessibilityIdentifier("pause-" + job.id)
    } else if !compact {
      Color.clear.frame(width: 44, height: 44).accessibilityHidden(true)
    }
  }

  private var track: some View {
    VStack(alignment: .leading, spacing: 7) {
      PadCopyTrack(
        progress: job.progress, tint: tint,
        animating: job.active || job.uploadReceiving
      ).frame(height: 6)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(job.transfersBytes ? "傳輸容量" : "工作進度")
        .accessibilityValue(job.capacity)
        .accessibilityIdentifier("track-" + job.id)
      Text(job.capacity).font(.caption.monospacedDigit()).foregroundStyle(.secondary)
        .padding(.bottom, 2)
        .accessibilityLabel(legacySummary.isEmpty ? job.capacity : legacySummary)
        .accessibilityIdentifier("copyBytes")
    }
  }

  private var legacySummary: String {
    job.detail + ((job.skipped ?? 0) > 0 ? " · 已略過 \(job.skipped ?? 0) 項" : "")
  }

  private var pauseLabel: String { job.kind == "copy" ? "暫停複製" : "暫停工作" }
  private var resumeLabel: String { job.kind == "copy" ? "繼續複製" : "繼續工作" }

  private var identity: some View {
    HStack(spacing: 10) {
      if !compact && showDetails {
        Button {
          detailsExpanded = !expanded
        } label: {
          jobGlyph
            .overlay(alignment: .bottomTrailing) {
              if expanded {
                Image(systemName: "chevron.down.circle.fill")
                  .font(.system(size: 11)).foregroundStyle(tint)
              }
            }
            .frame(width: 44, height: 44).contentShape(Rectangle())
            .finderPointerHighlight()
        }
        .buttonStyle(.plain)
        .padding(.horizontal, -5)
        .accessibilityLabel(expanded ? "收起工作詳細資料" : "顯示工作詳細資料")
        .accessibilityHint(job.panelTitle)
        .accessibilityIdentifier("details-" + job.id)
      } else {
        jobGlyph.accessibilityHidden(true)
      }
      VStack(alignment: .leading, spacing: 4) {
        Text(job.panelTitle).font(.subheadline.weight(.semibold))
          .foregroundStyle(job.permanent ? Color.red : Color.primary)
          .accessibilityIdentifier("title-" + job.id)
        if job.destination.isEmpty {
          status
        } else {
          ViewThatFits(in: .horizontal) {
            HStack(spacing: 7) {
              status
              Text("·").accessibilityHidden(true)
              destination
            }
            VStack(alignment: .leading, spacing: 2) {
              status
              destination
            }
          }
        }
      }.font(.caption).foregroundStyle(.secondary)
    }
  }

  private var jobGlyph: some View {
    Image(systemName: job.panelSymbol)
      .font(.system(size: 15, weight: .medium)).foregroundStyle(tint)
      .frame(width: 34, height: 34)
      .background(tint.opacity(0.12), in: RoundedRectangle(cornerRadius: 9))
  }

  private var destination: some View {
    Text(job.destination).lineLimit(1).truncationMode(.middle)
  }

  private var status: some View {
    let symbol = switch job.state {
    case "paused": "pause.circle"
    case "failed": "exclamationmark.circle"
    case "completed": "checkmark.circle"
    case "running" where job.progress != nil: "arrow.up.right"
    default: "clock"
    }
    return Label(job.panelStatus, systemImage: symbol)
      .foregroundStyle(job.state == "paused" ? Color(red: 1, green: 0.79, blue: 0.46) : tint)
      .accessibilityIdentifier("status-" + job.id)
  }

  private var metrics: some View {
    VStack(alignment: .trailing, spacing: 2) {
      if let percentage = job.percentage {
        Text(percentage).font(.title3.weight(.semibold).monospacedDigit()).foregroundStyle(tint)
          .accessibilityIdentifier("percent-" + job.id)
      }
      if let speed = job.speed {
        Text(speed).font(.caption.monospacedDigit()).foregroundStyle(.secondary)
          .accessibilityLabel("傳輸速度 " + speed)
          .accessibilityIdentifier("rate-" + job.id)
      }
    }
    .fixedSize(horizontal: true, vertical: false)
    .frame(minWidth: 83, alignment: .trailing)
  }

  @ViewBuilder private var attentionContent: some View {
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
    if job.state == "failed", let retry = job.actions.first(where: { $0 == "restart" || $0 == "resume" }) {
      Button(job.kind != "copy" ? "重試未完成項目" : retry == "restart" ? "重新複製未完成項目" : "從已保存位置繼續") {
        act(retry)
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
        Text("還原已移至回收筒的項目").frame(minHeight: compact ? 36 : 44).contentShape(Rectangle())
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
  }

  @ViewBuilder private var itemButton: some View {
    if job.count > 1 {
      Button {
        showingItems = true
      } label: {
        Text("檢視項目").font(.footnote).frame(minHeight: 44).contentShape(Rectangle())
      }
      .accessibilityIdentifier("job-items-" + job.id)
    }
  }

  @ViewBuilder private var secondaryControls: some View {
    if job.actions.contains("cancel") {
      button(job.kind == "copy" ? "取消複製" : "停止餘下項目", "xmark.circle.fill") {
        confirm = true
      }
    }
    if job.actions.contains("dismiss") || job.terminal {
      button("清除此工作紀錄", "checkmark.circle") { act("dismiss") }
    }
  }
  private func button(_ title: String, _ image: String, action: @escaping () -> Void) -> some View {
    Button(action: action) {
      Label(title, systemImage: image).font(.subheadline).frame(minHeight: 44)
        .contentShape(Rectangle())
    }
    .buttonStyle(.plain).accessibilityLabel(title)
  }
}

private struct PadCopyTrack: View {
  let progress: Double?
  let tint: Color
  let animating: Bool
  @Environment(\.accessibilityReduceMotion) private var reduceMotion

  var body: some View {
    GeometryReader { geometry in
      ZStack(alignment: .leading) {
        Capsule().fill(.primary.opacity(0.11))
        if let progress {
          Capsule().fill(tint).frame(width: geometry.size.width * progress)
        } else if animating {
          if reduceMotion {
            Capsule().strokeBorder(tint.opacity(0.65), style: StrokeStyle(lineWidth: 1, dash: [3, 4]))
          } else {
            TimelineView(.animation(minimumInterval: 1.0 / 30)) { timeline in
              let time = timeline.date.timeIntervalSinceReferenceDate.truncatingRemainder(dividingBy: 1.8)
              let width = min(40, geometry.size.width * 0.2)
              let offset = (geometry.size.width - width) * (0.5 - 0.5 * cos(time * 2 * .pi / 1.8))
              Capsule().fill(tint).frame(width: width).offset(x: offset)
            }
          }
        }
      }
    }
  }
}

private struct JobItemsSheet: View {
  struct Item: Decodable, Identifiable {
    let ordinal: Int, source: String, path: String, state: String
    let toSource: String?, toPath: String?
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
            if let toSource = item.toSource, let toPath = item.toPath {
              Text("→ " + toSource + toPath).font(.subheadline)
            }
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
