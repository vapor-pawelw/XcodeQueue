// swift Resources/AppIcon.swift <output.iconset>
// Draw in a 1024-unit, top-left coordinate system. No AppKit or window server.
import CoreGraphics
import Foundation
import ImageIO

private let sRGB = CGColorSpace(name: CGColorSpace.sRGB)!

private func color(_ rgb: Int, _ alpha: CGFloat = 1) -> CGColor {
    let channels = [rgb >> 16, (rgb >> 8) & 255, rgb & 255].map { CGFloat($0) / 255 }
    return CGColor(colorSpace: sRGB, components: channels + [alpha])!
}

private func tile(inset: CGFloat) -> CGPath {
    let path = CGMutablePath()
    let side = 1024 - 2 * inset
    path.move(to: CGPoint(x: 512, y: inset))
    for corner in 0..<4 {
        let transform = CGAffineTransform(translationX: 512, y: 512)
            .rotated(by: CGFloat(corner) * .pi / 2)
            .scaledBy(x: side, y: side)
        func point(_ x: CGFloat, _ y: CGFloat) -> CGPoint {
            CGPoint(x: 0.5 - x, y: y - 0.5).applying(transform)
        }
        path.addLine(to: point(0.35, 0))
        path.addCurve(to: point(0.073, 0.073), control1: point(0.21, 0), control2: point(0.137, 0.009))
        path.addCurve(to: point(0, 0.35), control1: point(0.009, 0.137), control2: point(0, 0.21))
    }
    path.closeSubpath()
    return path
}

// Extend the vertical sides for the edge of each card, then draw its face at depth zero.
private func card(at y: CGFloat, depth: CGFloat = 0, small: Bool) -> CGPath {
    let path = CGMutablePath()
    let width: CGFloat = small ? 338 : 300
    let height: CGFloat = small ? 199 : 185
    func p(_ x: CGFloat, _ dy: CGFloat) -> CGPoint { CGPoint(x: 512 + x, y: y + dy) }
    path.move(to: p(-44, 12 - height))
    path.addQuadCurve(to: p(44, 12 - height), control: p(0, -height - 13))
    path.addLine(to: p(width - 20, -35))
    path.addQuadCurve(to: p(width, 0), control: p(width, -23))
    path.addLine(to: p(width, depth))
    path.addQuadCurve(to: p(width - 20, depth + 35), control: p(width, depth + 23))
    path.addLine(to: p(44, depth + height - 12))
    path.addQuadCurve(to: p(-44, depth + height - 12), control: p(0, depth + height + 13))
    path.addLine(to: p(20 - width, depth + 35))
    path.addQuadCurve(to: p(-width, depth), control: p(-width, depth + 23))
    path.addLine(to: p(-width, 0))
    path.addQuadCurve(to: p(20 - width, -35), control: p(-width, -23))
    path.closeSubpath()
    return path
}

private func play(at y: CGFloat, small: Bool) -> CGPath {
    let path = CGMutablePath()
    let height: CGFloat = small ? 116 : 101
    let radius: CGFloat = small ? 10 : 21
    let top = CGPoint(x: 448, y: y - height)
    let tip = CGPoint(x: small ? 676 : 649, y: y)
    let bottom = CGPoint(x: 448, y: y + height)
    path.move(to: CGPoint(x: 448, y: y))
    path.addArc(tangent1End: top, tangent2End: tip, radius: radius)
    path.addArc(tangent1End: tip, tangent2End: bottom, radius: radius)
    path.addArc(tangent1End: bottom, tangent2End: top, radius: radius)
    path.closeSubpath()
    return path
}

private func render(pixels: Int) -> CGImage {
    let ctx = CGContext(data: nil, width: pixels, height: pixels, bitsPerComponent: 8,
                        bytesPerRow: 0, space: sRGB, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!
    let scale = CGFloat(pixels) / 1024
    ctx.translateBy(x: 0, y: CGFloat(pixels))
    ctx.scaleBy(x: scale, y: -scale)

    func shadow(_ path: CGPath, _ offset: CGFloat, _ blur: CGFloat, _ opacity: CGFloat) {
        ctx.saveGState()
        // Bitmap shadows use device coordinates even in a flipped context.
        ctx.setShadow(offset: CGSize(width: 0, height: -offset * scale), blur: blur * scale,
                      color: color(0x040626, opacity))
        ctx.addPath(path)
        ctx.setFillColor(color(0x142075))
        ctx.fillPath()
        ctx.restoreGState()
    }
    func gradient(_ path: CGPath, _ colors: [CGColor], from start: CGPoint, to end: CGPoint) {
        ctx.saveGState()
        ctx.addPath(path)
        ctx.clip()
        let ramp = CGGradient(colorsSpace: sRGB, colors: colors as CFArray, locations: nil)!
        ctx.drawLinearGradient(ramp, start: start, end: end,
                               options: [.drawsBeforeStartLocation, .drawsAfterEndLocation])
        ctx.restoreGState()
    }
    func rim(_ path: CGPath, _ width: CGFloat, _ top: CGColor, _ bottom: CGColor) {
        let bounds = path.boundingBoxOfPath
        let edge = path.copy(strokingWithWidth: width, lineCap: .round, lineJoin: .round, miterLimit: 1)
        ctx.saveGState()
        ctx.addPath(path)
        ctx.clip()
        gradient(edge, [top, bottom], from: CGPoint(x: 512, y: bounds.minY), to: CGPoint(x: 512, y: bounds.maxY))
        ctx.restoreGState()
    }
    func glow(_ x: CGFloat, _ y: CGFloat, _ radius: CGFloat, _ rgb: Int, _ opacity: CGFloat) {
        let center = CGPoint(x: x, y: y)
        let colors = [color(rgb, opacity), color(rgb, 0)]
        let ramp = CGGradient(colorsSpace: sRGB, colors: colors as CFArray, locations: nil)!
        ctx.drawRadialGradient(ramp, startCenter: center, startRadius: 0, endCenter: center, endRadius: radius, options: [])
    }

    let small = pixels <= 32
    let base = tile(inset: small ? 64 : pixels == 64 ? 80 : 100)
    shadow(base, 21, 29, 0.22)
    gradient(base, [color(0x4038c8), color(0x172b97), color(0x101044)],
             from: CGPoint(x: 220, y: 110), to: CGPoint(x: 700, y: 940))
    ctx.saveGState()
    ctx.addPath(base)
    ctx.clip()
    glow(764, 195, 665, 0x179aff, 0.95)
    glow(228, 840, 470, 0x4259ff, 0.70)
    glow(163, 107, 472, 0x8c79ff, 0.51)
    if !small {
        rim(base, 22, color(0xffffff, 0.17), color(0x000136, 0.28))
        rim(base, 8, color(0xffffff, 0.34), color(0x000136, 0.05))
    }
    ctx.restoreGState()

    // At 16 and 32 px use more of the canvas and replace the bevels and soft
    // shadows with a fine dark separation. The play mark starts on a pixel edge.
    let spacing: CGFloat = pixels == 16 ? 128 : small ? 114 : 105
    let surface: CGFloat = small ? 400 : 402
    let cards: [(face: [Int], edge: [Int], depth: CGFloat)] = [
        ([0x69caff, 0x6697ff, 0x6097ff], [0x7fbbff, 0x296ada, 0x5994ff, 0x2445c5, 0x6593f6], 10),
        ([0xccf8ff, 0x70e2ff, 0x53cdff], [0x97eaff, 0x2989e1, 0x6eceff, 0x2186e4, 0xa0efff], 14),
        ([0xffffff, 0xf5fdff, 0xe2f3ff], [0xf8fdff, 0x94c4ee, 0xe0f3ff, 0x85cbfc, 0xb5eaff], 17),
    ]
    for (index, palette) in cards.enumerated() {
        let y = surface + CGFloat(2 - index) * spacing
        let face = card(at: y, small: small)
        if small {
            ctx.addPath(card(at: y + 0.6 / scale, small: true))
            ctx.setFillColor(color(0x10215b, 0.86))
            ctx.fillPath()
        } else {
            let edge = card(at: y, depth: palette.depth, small: false)
            shadow(edge, 16, 28, 0.39)
            gradient(edge, palette.edge.map { color($0) }, from: CGPoint(x: 212, y: y), to: CGPoint(x: 812, y: y))
        }
        gradient(face, palette.face.map { color($0) }, from: CGPoint(x: 456, y: y - 185), to: CGPoint(x: 568, y: y + 185))
        if !small { rim(face, 6, color(0xffffff, 0.74), color(0xffffff, 0.35)) }
    }
    let mark = play(at: pixels == 16 ? 416 : surface, small: small)
    gradient(mark, [color(0x14277e), color(0x2a5ef6)],
             from: CGPoint(x: 448, y: surface - 88), to: CGPoint(x: 536, y: surface + 88))
    if !small { rim(mark, 15, color(0x0c1650, 0.55), color(0x0c1650, 0)) }
    return ctx.makeImage()!
}

guard CommandLine.arguments.count == 2 else {
    FileHandle.standardError.write(Data("Usage: swift Resources/AppIcon.swift OUTPUT.iconset\n".utf8))
    exit(2)
}
let iconset = URL(fileURLWithPath: CommandLine.arguments[1], isDirectory: true)
try FileManager.default.createDirectory(at: iconset, withIntermediateDirectories: true)
for size in [16, 32, 128, 256, 512] {
    for scale in [1, 2] {
        let suffix = scale == 1 ? "" : "@2x"
        let file = iconset.appendingPathComponent("icon_\(size)x\(size)\(suffix).png")
        guard let output = CGImageDestinationCreateWithURL(file as CFURL, "public.png" as CFString, 1, nil) else {
            throw CocoaError(.fileWriteUnknown)
        }
        CGImageDestinationAddImage(output, render(pixels: size * scale), nil)
        guard CGImageDestinationFinalize(output) else { throw CocoaError(.fileWriteUnknown) }
    }
}
