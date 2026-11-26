// Renders the ADSBWatch app icon (1024x1024 PNG): white airplane on a blue sky gradient.
// Usage: swift scripts/make-icon.swift <out.png>
import AppKit

let size = 1024
let out = CommandLine.arguments.count > 1 ? CommandLine.arguments[1] : "icon.png"

let rep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: size, pixelsHigh: size,
                           bitsPerSample: 8, samplesPerPixel: 4, hasAlpha: true, isPlanar: false,
                           colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)!
NSGraphicsContext.saveGraphicsState()
NSGraphicsContext.current = NSGraphicsContext(bitmapImageRep: rep)

// Background: macOS-style rounded square with vertical gradient and soft shadow.
let rect = NSRect(x: 100, y: 100, width: 824, height: 824)
let bg = NSBezierPath(roundedRect: rect, xRadius: 185, yRadius: 185)
NSGraphicsContext.saveGraphicsState()
let shadow = NSShadow()
shadow.shadowColor = NSColor(white: 0, alpha: 0.35)
shadow.shadowBlurRadius = 24
shadow.shadowOffset = NSSize(width: 0, height: -10)
shadow.set()
NSColor(red: 0.1, green: 0.3, blue: 0.6, alpha: 1).setFill()
bg.fill()
NSGraphicsContext.restoreGraphicsState()
NSGradient(starting: NSColor(red: 0.36, green: 0.68, blue: 0.95, alpha: 1),
           ending: NSColor(red: 0.07, green: 0.25, blue: 0.58, alpha: 1))!.draw(in: bg, angle: -90)

// Radar rings behind the plane.
NSColor(white: 1, alpha: 0.18).setStroke()
for r in [230.0, 340.0] {
    let ring = NSBezierPath(ovalIn: NSRect(x: 512 - r, y: 512 - r, width: 2 * r, height: 2 * r))
    ring.lineWidth = 10
    ring.stroke()
}

// Airplane (top view, nose up), tilted 35 degrees to the right. Right half, mirrored for the left.
let half: [(Double, Double)] = [
    (0, 880), (38, 815), (46, 640), (350, 400), (350, 335), (48, 465),
    (36, 300), (175, 215), (175, 165), (30, 215), (0, 150),
]
let plane = NSBezierPath()
plane.move(to: NSPoint(x: 512 + half[0].0, y: half[0].1))
for p in half.dropFirst() { plane.line(to: NSPoint(x: 512 + p.0, y: p.1)) }
for p in half.dropFirst().reversed() { plane.line(to: NSPoint(x: 512 - p.0, y: p.1)) }
plane.close()
plane.lineJoinStyle = .round

var t = AffineTransform()
t.translate(x: 512, y: 512)
t.rotate(byDegrees: -35)
t.scale(0.82)
t.translate(x: -512, y: -515)
plane.transform(using: t)

NSGraphicsContext.saveGraphicsState()
let ps = NSShadow()
ps.shadowColor = NSColor(white: 0, alpha: 0.3)
ps.shadowBlurRadius = 18
ps.shadowOffset = NSSize(width: 0, height: -8)
ps.set()
NSColor.white.setFill()
plane.fill()
NSGraphicsContext.restoreGraphicsState()

NSGraphicsContext.restoreGraphicsState()
try! rep.representation(using: .png, properties: [:])!.write(to: URL(fileURLWithPath: out))
