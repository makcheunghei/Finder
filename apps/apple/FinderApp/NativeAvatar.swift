import CoreTransferable
import ImageIO
import PhotosUI
import SwiftUI
import UniformTypeIdentifiers

struct NativeAvatarBadge: View {
  let username: String
  let image: UIImage?
  let size: CGFloat

  var body: some View {
    Group {
      if let image {
        Image(uiImage: image).renderingMode(.original).resizable().scaledToFill()
      } else {
        Text(String(username.prefix(1)).uppercased())
          .font(.system(size: size * 0.5, weight: .bold))
          .foregroundStyle(.white)
          .frame(width: size, height: size)
          .background(.tint)
      }
    }
    .frame(width: size, height: size)
    .clipShape(Circle())
  }
}

struct NativeAvatarEditor: View {
  let account: NativeAccount
  let client: FinderClient
  let sessionID: UUID
  @State private var photo: PhotosPickerItem?
  @State private var pickingPhoto = false
  @State private var pickingFile = false
  @State private var preparing = false
  @State private var issue: String?

  var body: some View {
    HStack(spacing: 12) {
      NativeAvatarBadge(username: account.username, image: client.avatarImage, size: 52)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(client.avatarImage == nil ? "帳戶縮寫" : "自訂頭像")
        .accessibilityIdentifier("accountAvatar")
      VStack(alignment: .leading, spacing: 3) {
        Text(account.username).font(.headline)
        Menu("更改頭像") {
          Button("從相片圖庫選取", systemImage: "photo.on.rectangle") { pickingPhoto = true }
          Button("從檔案選取", systemImage: "folder") { pickingFile = true }
          Button("重設頭像", systemImage: "arrow.counterclockwise", role: .destructive) {
            edit { nil }
          }
        }
        .accessibilityIdentifier("changeAvatar")
        .disabled(preparing || client.updatingAvatar)
      }
      Spacer()
      if preparing || client.updatingAvatar { ProgressView().controlSize(.small) }
    }
    .photosPicker(isPresented: $pickingPhoto, selection: $photo, matching: .images)
    .onChange(of: photo) { _, selection in
      guard let selection else { return }
      photo = nil
      edit {
        guard let upload = try await selection.loadTransferable(type: AvatarUpload.self) else {
          throw AvatarUpload.invalidImage
        }
        return upload.png
      }
    }
    .fileImporter(isPresented: $pickingFile, allowedContentTypes: [.image]) { result in
      switch result {
      case .success(let url):
        edit {
          try await Task.detached(priority: .userInitiated) {
            let scoped = url.startAccessingSecurityScopedResource()
            defer { if scoped { url.stopAccessingSecurityScopedResource() } }
            return try AvatarUpload(file: url).png
          }.value
        }
      case .failure(let error):
        if (error as NSError).code != NSUserCancelledError { issue = error.localizedDescription }
      }
    }
    .alert("未能更新頭像", isPresented: Binding(get: { issue != nil }, set: { if !$0 { issue = nil } })) {
      Button("好", role: .cancel) {}
    } message: {
      Text(issue ?? "")
    }
    .task(id: sessionID) { await client.refreshAvatar() }
  }

  private func edit(_ prepare: @escaping () async throws -> Data?) {
    guard !preparing, !client.updatingAvatar else { return }
    preparing = true
    Task {
      defer { preparing = false }
      do {
        let png = try await prepare()
        try await client.updateAvatar(png, account: account, generation: sessionID)
      } catch {
        if client.sessionGeneration == sessionID { issue = error.localizedDescription }
      }
    }
  }
}

private struct AvatarUpload: Transferable {
  let png: Data
  static let invalidImage = ServiceError(status: 0, message: "無法讀取這張圖片，請選擇另一張。")

  static var transferRepresentation: some TransferRepresentation {
    FileRepresentation(importedContentType: .image) { file in try AvatarUpload(file: file.file) }
  }

  init(file: URL) throws {
    let options: [CFString: Any] = [
      kCGImageSourceCreateThumbnailFromImageAlways: true,
      kCGImageSourceCreateThumbnailWithTransform: true,
      kCGImageSourceThumbnailMaxPixelSize: 2048,
      kCGImageSourceShouldCacheImmediately: true,
    ]
    guard
      let source = CGImageSourceCreateWithURL(
        file as CFURL, [kCGImageSourceShouldCache: false] as CFDictionary),
      let thumbnail = CGImageSourceCreateThumbnailAtIndex(source, 0, options as CFDictionary)
    else { throw Self.invalidImage }
    let side = min(thumbnail.width, thumbnail.height)
    let crop = CGRect(
      x: (thumbnail.width - side) / 2, y: (thumbnail.height - side) / 2, width: side, height: side)
    let pixels = min(side, 512)
    guard pixels > 0, let square = thumbnail.cropping(to: crop),
      let space = CGColorSpace(name: CGColorSpace.sRGB),
      let canvas = CGContext(
        data: nil, width: pixels, height: pixels, bitsPerComponent: 8, bytesPerRow: 0,
        space: space, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)
    else { throw Self.invalidImage }
    canvas.interpolationQuality = .high
    canvas.draw(square, in: CGRect(x: 0, y: 0, width: pixels, height: pixels))
    let output = NSMutableData()
    guard let image = canvas.makeImage(),
      let destination = CGImageDestinationCreateWithData(
        output, UTType.png.identifier as CFString, 1, nil)
    else { throw Self.invalidImage }
    CGImageDestinationAddImage(destination, image, nil)
    guard CGImageDestinationFinalize(destination), output.length <= 2 * 1024 * 1024 else {
      throw Self.invalidImage
    }
    png = output as Data
  }
}
