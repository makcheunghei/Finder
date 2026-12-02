// SPDX-License-Identifier: GPL-3.0-only
// Original vector masters for the public Finder client. Run from apps/apple on macOS.
// All shapes and letterforms below are drawn from coordinates, without external images or fonts.
import AppKit
import Foundation
import ImageIO
import UniformTypeIdentifiers

let catalog = URL(fileURLWithPath: "FinderApp/Assets.xcassets", isDirectory: true)
let space = CGColorSpace(name: CGColorSpace.sRGB)!

func gradient(_ id: String, _ top: String, _ bottom: String) -> String {
  #"<linearGradient id="\#(id)" x1="0" y1="0" x2=".26" y2="1"><stop stop-color="\#(top)"/><stop offset="1" stop-color="\#(bottom)"/></linearGradient>"#
}
let paints = gradient("back", "#3783AE", "#21567F")
  + gradient("front", "#59C5E9", "#308BBF")
  + gradient("paper", "#FAFCFA", "#DCE8ED")
  + gradient("plate", "#1E4A63", "#102C41")
  + gradient("rim", "#87D9EE", "#57BADD")

func path(_ shape: String, fill: String) -> String {
  #"<path d="\#(shape)" fill="\#(fill)"/>"#
}
func stroke(_ shape: String, _ color: String, width: Double = 3.4) -> String {
  #"<path d="\#(shape)" fill="none" stroke="\#(color)" stroke-width="\#(width)" stroke-linecap="round" stroke-linejoin="round"/>"#
}
func rect(_ x: Int, _ y: Int, _ w: Int, _ h: Int, _ radius: Int, _ fill: String) -> String {
  #"<rect x="\#(x)" y="\#(y)" width="\#(w)" height="\#(h)" rx="\#(radius)" fill="\#(fill)"/>"#
}

// An index wallet. The sloping opening exposes two cards and a small ochre index tab.
let wallet =
  path("M8 28 Q8 21 15 21 H32 L40 27 H81 Q87 27 87 34 V72 Q87 78 80 78 H15 Q8 78 8 71 Z", fill: "url(#back)")
  + path("M14 33 Q14 30 18 30 H68 V25 Q68 22 72 22 H79 Q82 22 82 26 V64 H14 Z", fill: "#F6BD61")
  + path("M14 37 Q14 34 18 34 H75 Q79 34 79 38 V66 H14 Z", fill: "#E5F5F5")
  + path("M7 45 Q7 40 12 40 H40 Q45 40 49 37 L54 33 Q57 31 61 31 H85 Q90 31 89 37 L85 71 Q84 79 76 79 H16 Q10 79 9 73 Z", fill: "url(#front)")
  + stroke("M12 42 H40 Q45 42 50 38 L55 34 Q58 32 62 32 H84", "#95E2F2", width: 1.5)
  + stroke("M18 69 H33", "#287AA5", width: 2.3)
  + stroke("M18 68 H33", "#9AE3EE", width: 1.4)
  + rect(65,42,14,5,2,"#D5F3F5")

// The launcher uses the same stationery motif, with a taller stack on an opaque ground.
let stationery = stroke("M21 73 L75 73", "#19384D", width: 7)
  + #"<g transform="translate(1 -5)"><g transform="rotate(-9 46 49)">"#
  + rect(25,19,39,45,4,"#3B8B9D") + rect(31,15,40,49,4,"#A4E1DB")
  + rect(37,12,40,50,4,"url(#paper)") + rect(44,20,17,3,1,"#94ACB6")
  + rect(44,26,24,2,1,"#C2D6DB") + "</g>"
  + path("M13 46 Q12 42 17 42 H42 Q45 42 48 40 L53 36 H78 Q84 36 83 43 L79 71 Q78 79 70 79 H22 Q16 79 16 73 Z",fill:"url(#front)")
  + stroke("M18 44 H42 Q45 44 49 41 L54 38 H78", "#A6E8F1", width: 1.6)
  + rect(54,49,18,6,2,"#FFE0A7")
  + stroke("M24 68 H38", "#237DA7", width: 2.3) + "</g>"

let appMark = rect(0,0,96,96,0,"url(#plate)") + stationery

let letters: [Character: String] = [
  "A":"M0 8 L2.5 0 L5 8 M1 5 H4", "C":"M5 1 Q4 0 2.5 0 Q0 0 0 3 V5 Q0 8 2.5 8 Q4 8 5 7",
  "D":"M0 8 V0 H2 Q5 0 5 3 V5 Q5 8 2 8 Z", "E":"M5 0 H0 V8 H5 M0 4 H4",
  "F":"M5 0 H0 V8 M0 4 H4", "G":"M5 1 Q4 0 2.5 0 Q0 0 0 3 V5 Q0 8 3 8 H5 V4.5 H3",
  "H":"M0 0 V8 M5 0 V8 M0 4 H5", "I":"M1 0 H4 M2.5 0 V8 M1 8 H4",
  "J":"M5 0 V5 Q5 8 2.5 8 Q0 8 0 6", "L":"M0 0 V8 H5",
  "M":"M0 8 V0 L2.5 4 L5 0 V8", "N":"M0 8 V0 L5 8 V0",
  "O":"M2.5 0 Q5 0 5 2.5 V5.5 Q5 8 2.5 8 Q0 8 0 5.5 V2.5 Q0 0 2.5 0 Z",
  "P":"M0 8 V0 H2.5 Q5 0 5 2.2 Q5 4.5 2.5 4.5 H0",
  "R":"M0 8 V0 H2.5 Q5 0 5 2.2 Q5 4.5 2.5 4.5 H0 M2.5 4.5 L5 8",
  "S":"M5 .6 Q4 0 2.6 0 Q0 0 0 2 Q0 3.5 2.5 4 Q5 4.5 5 6 Q5 8 2.5 8 Q1 8 0 7.4",
  "T":"M0 0 H5 M2.5 0 V8", "V":"M0 0 L2.5 8 L5 0", "X":"M0 0 L5 8 M5 0 L0 8",
  "Y":"M0 0 L2.5 4 L5 0 M2.5 4 V8", "Z":"M0 0 H5 L0 8 H5",
  "3":"M0 1 Q1 0 2.5 0 Q5 0 5 2 Q5 4 2.5 4 H2 M2.5 4 Q5 4 5 6 Q5 8 2.5 8 Q1 8 0 7",
  "4":"M4 8 V0 L0 5 H5"
]

func label(_ text: String) -> String {
  let width = (text.count - 1) * 8 + 5
  return text.enumerated().map { i, ch in
    guard let glyph = letters[ch] else { fatalError("Missing letter: \(ch)") }
    return #"<g transform="translate(\#(48 - Double(width)/2 + Double(i * 8)) 66)">"# + stroke(glyph,"#FFFFFF",width:1.45) + "</g>"
  }.joined()
}

enum Family {
  case page, text, archive, music, movie, photo, code, grid, ink
  var color: String {
    switch self {
    case .page: "#517589"; case .text: "#3D749B"; case .archive: "#9C6339"
    case .music: "#91528D"; case .movie: "#765791"; case .photo: "#397F73"
    case .code: "#526F9E"; case .grid: "#45805B"; case .ink: "#BA5658"
    }
  }
  var drawing: String {
    switch self {
    case .page: return stroke("M34 37 H60 M34 44 H56 M34 51 H49",color)
    case .text: return stroke("M34 35 H59 M34 42 H53 M34 49 H60",color)
    case .archive: return stroke("M44 28 V50 M49 31 H52 M44 35 H47 M49 39 H52 M44 43 H47",color,width:3)
        + rect(42,48,10,6,2,color)
    case .music: return stroke("M32 43 H35 L38 35 L42 51 L47 28 L52 52 L56 37 L59 43 H63",color)
    case .movie: return rect(31,31,34,22,4,color) + path("M45 36 L54 42 L45 48 Z",fill:"#F1EAF5")
    case .photo: return rect(33,30,30,23,4,color)
        + path("M35 49 L43 39 L48 45 L53 38 L61 49 Z",fill:"#E0F4E6")
        + ##"<circle cx="42" cy="36" r="2.4" fill="#FFE2AA"/>"##
    case .code: return stroke("M40 35 L33 42 L40 49 M55 35 L62 42 L55 49 M51 32 L45 52",color)
    case .grid: return stroke("M33 32 H62 V51 H33 Z M33 39 H62 M43 32 V51 M52 39 V51",color,width:2.7)
    case .ink: return stroke("M34 47 Q41 42 43 32 Q45 25 47 32 L49 43 Q53 49 62 46 M35 49 Q44 43 60 41",color,width:2.9)
    }
  }
}

func document(_ ext: String, _ family: Family) -> String {
  path("M24 8 H59 L75 24 V83 Q75 89 69 89 H25 Q19 89 19 83 V14 Q19 8 24 8 Z",fill:"#233F51")
    + path("M25 6 H57 L73 22 V81 Q73 86 68 86 H25 Q20 86 20 81 V12 Q20 6 25 6 Z",fill:"url(#paper)")
    + path("M57 6 V18 Q57 23 62 23 H73 Z",fill:"#BDD0D6")
    + rect(26,13,15,3,1,family.color)
    + family.drawing + rect(24,59,45,22,4,family.color) + label(ext)
}

let disk = path("M23 15 H72 Q77 15 78 20 L86 66 Q87 76 80 80 H17 Q10 78 11 66 L17 22 Q18 15 23 15 Z",fill:"#345169")
  + path("M25 18 H69 Q73 18 74 24 L80 58 H17 L21 25 Q22 18 25 18 Z",fill:"url(#paper)")
  + rect(17,61,62,13,4,"#567489") + rect(23,66,22,3,1,"#B5C7D0") + rect(68,65,7,5,2,"#A4DFCD")
let trash = path("M25 31 H71 L67 77 Q67 83 60 83 H36 Q29 83 29 77 Z",fill:"url(#back)")
  + path("M30 34 H66 L63 75 Q63 78 59 78 H37 Q34 78 34 74 Z",fill:"url(#rim)")
  + stroke("M40 43 L42 69 M54 43 L53 69","#4091A6",width:3)
  + rect(20,25,56,7,3,"#8ACACE") + rect(36,18,24,8,4,"#4B8798")
let families: [String: Family] = [
  "document":.page,"pdf":.ink,"txt":.text,"rtf":.text,"docx":.text,"md":.text,
  "html":.code,"json":.code,"py":.code,"xlsx":.grid,"jpg":.photo,"heic":.photo,"png":.photo,
  "mov":.movie,"mp4":.movie,"mp3":.music,"zip":.archive
]

func render(_ body: String, pixels: Int, opaque: Bool, to url: URL) throws {
  let source = #"<svg xmlns="http://www.w3.org/2000/svg" width="\#(pixels)" height="\#(pixels)" viewBox="0 0 96 96"><defs>\#(paints)</defs>\#(body)</svg>"#
  guard let image = NSImage(data: Data(source.utf8)),
    let context = CGContext(data:nil,width:pixels,height:pixels,bitsPerComponent:8,bytesPerRow:0,
                            space:space,bitmapInfo: opaque ? CGImageAlphaInfo.noneSkipLast.rawValue : CGImageAlphaInfo.premultipliedLast.rawValue)
  else { throw CocoaError(.coderInvalidValue) }
  let frame = CGRect(x:0,y:0,width:pixels,height:pixels)
  var box = frame
  guard let vector = image.cgImage(forProposedRect:&box,context:nil,hints:nil) else { throw CocoaError(.coderInvalidValue) }
  context.draw(vector,in:frame)
  guard let raster=context.makeImage(),
    let destination=CGImageDestinationCreateWithURL(url as CFURL,UTType.png.identifier as CFString,1,nil)
  else { throw CocoaError(.fileWriteUnknown) }
  CGImageDestinationAddImage(destination,raster,nil)
  guard CGImageDestinationFinalize(destination) else { throw CocoaError(.fileWriteUnknown) }
}

try render(appMark,pixels:1024,opaque:true,to:catalog.appendingPathComponent("AppIcon.appiconset/Finder.png"))
var graphics = ["finder":rect(3,3,90,90,18,"url(#plate)") + #"<g transform="translate(6 5) scale(.88)">"# + stationery + "</g>", "finder-folder":wallet,"disk":disk,"dmg":disk + rect(40,29,16,16,3,"#B48349"),"trash":trash]
for (name,family) in families { graphics[name] = document(name == "document" ? "DOC" : name.uppercased(),family) }
for (name,body) in graphics.sorted(by:{ $0.key < $1.key }) {
  try render(body,pixels:256,opaque:false,to:catalog.appendingPathComponent("File-\(name).imageset/icon.png"))
}
print("Rendered \(graphics.count + 1) original public-release icons.")
