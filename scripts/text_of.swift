// Prints the text in PDF files and pictures as "<file>:<text>" lines, for check_private.sh: the text of a PDF, the
// text that can be read in a picture, their descriptions (author, software ...) and whether a picture holds a
// position. Usage: swift text_of.swift < list of files, one per line. Needs macOS.
import Foundation
import ImageIO
import PDFKit
import Vision

var failed = false
let lock = NSLock()

func show(_ file: String, _ text: String) {
    lock.lock()
    defer { lock.unlock() }
    for line in text.split(whereSeparator: \.isNewline) { print("\(file):\(line)") }
}

// Not a picture or PDF, whatever its name says: check_private.sh searches its bytes like those of any file.
func skip(_ file: String) {
    FileHandle.standardError.write("note: \(file) is not a readable picture or PDF\n".data(using: .utf8)!)
}

func fail(_ file: String, _ why: String) {
    lock.lock()
    defer { lock.unlock() }
    failed = true
    FileHandle.standardError.write("error: \(file): \(why)\n".data(using: .utf8)!)
}

func readable(_ picture: CGImage, _ file: String) {
    let request = VNRecognizeTextRequest()
    request.recognitionLevel = .accurate
    request.usesLanguageCorrection = false
    do { try VNImageRequestHandler(cgImage: picture).perform([request]) } catch { return fail(file, "\(error)") }
    for found in request.results ?? [] { show(file, found.topCandidates(1).first?.string ?? "") }
}

func look(_ file: String) {
    let url = URL(fileURLWithPath: file)
    if file.lowercased().hasSuffix(".pdf") {
        guard let pdf = PDFDocument(url: url) else { return skip(file) }
        show(file, pdf.string ?? "")
        show(file, "\(pdf.documentAttributes ?? [:])")
        return
    }
    guard let source = CGImageSourceCreateWithURL(url as CFURL, nil), let picture = CGImageSourceCreateImageAtIndex(source, 0, nil) else {
        return skip(file)
    }
    let about = CGImageSourceCopyPropertiesAtIndex(source, 0, nil) as? [CFString: Any] ?? [:]
    show(file, "\(about)")
    if about[kCGImagePropertyGPSDictionary] != nil { show(file, "GPS position in the picture") }
    if picture.width >= 100 && picture.height >= 100 { readable(picture, file) }
}

var files: [String] = []
while let line = readLine() { files.append(line) }
DispatchQueue.concurrentPerform(iterations: files.count) { i in autoreleasepool { look(files[i]) } }
exit(failed ? 1 : 0)
