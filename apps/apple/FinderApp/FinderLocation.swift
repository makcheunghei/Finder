import FileProvider
import Foundation

@MainActor enum FinderLocation {
  private static var pending: Task<Void, Never>?
  static func update(_ account: ProviderAccount?) {
    do { try ProviderAccount.activate(account) } catch {
      UserDefaults.standard.set(error.localizedDescription, forKey: "filesLocationError")
      return
    }
    let previous = pending
    pending = Task {
      await previous?.value
      guard ProviderAccount.current == account else { return }
      do {
        let domains = try await NSFileProviderManager.domains()
        for old in domains where old.identifier != account?.identifier {
          try await NSFileProviderManager.remove(old)
        }
        guard let account, ProviderAccount.current == account else { return }
        let domain = NSFileProviderDomain(identifier: account.identifier, displayName: "Finder")
        let existing = domains.first { $0.identifier == domain.identifier }
        var register = existing == nil
        if #available(iOS 18, *) {
          domain.supportsSyncingTrash = false
          register = existing?.supportsSyncingTrash != false
        }
        if register {
          try await NSFileProviderManager.add(domain)
        }
        signal()
        UserDefaults.standard.removeObject(forKey: "filesLocationError")
      } catch {
        UserDefaults.standard.set(error.localizedDescription, forKey: "filesLocationError")
      }
    }
  }
  static func signal() {
    guard let account = ProviderAccount.current,
      let manager = NSFileProviderManager(
        for: NSFileProviderDomain(identifier: account.identifier, displayName: "Finder"))
    else { return }
    Task {
      try? await manager.signalEnumerator(for: .workingSet)
    }
  }
}
