import CoreImage
import CoreImage.CIFilterBuiltins
import GoonersPayKit
import SwiftUI
import UIKit
import UniformTypeIdentifiers

/// A QR code, always dark on white with a quiet zone so any camera reads it.
struct QRCodeView: View {
    let text: String
    let label: String
    var size: CGFloat = 260

    var body: some View {
        Group {
            if let image = Self.render(text) {
                Image(decorative: image, scale: 1).interpolation(.none).resizable()
            } else {
                Color.white
            }
        }
        .frame(width: size, height: size)
        .padding(8)
        .background(Color.white)
        .accessibilityElement()
        .accessibilityLabel(label)
    }

    static func render(_ text: String) -> CGImage? {
        let filter = CIFilter.qrCodeGenerator()
        filter.message = Data(text.utf8)
        filter.correctionLevel = "M"
        guard let output = filter.outputImage?.transformed(by: CGAffineTransform(scaleX: 10, y: 10)) else { return nil }
        return CIContext().createCGImage(output, from: output.extent)
    }
}

/// The counter's Pix code as a page to print (A4, the console's words), for the share sheet.
struct CounterPoster: Transferable {
    let shop: String
    let brCode: String

    static var transferRepresentation: some TransferRepresentation {
        DataRepresentation(exportedContentType: .pdf) { (p: CounterPoster) in
            await Poster.pdf(shop: p.shop, code: p.brCode, above: ["Pague com Pix"], below: ["Leia o código no app do seu banco e digite o valor."])
        }
        .suggestedFileName("pix-do-balcao.pdf")
    }
}

/// A payment link as a page to print.
struct LinkPoster: Transferable {
    let shop, title, price, url: String

    static var transferRepresentation: some TransferRepresentation {
        DataRepresentation(exportedContentType: .pdf) { (p: LinkPoster) in
            await Poster.pdf(shop: p.shop, code: p.url, above: [p.title, p.price], below: [Wording.linkScan, p.url])
        }
        .suggestedFileName("link.pdf")
    }
}

/// The shop's key under a password, as a page to print.
struct KeyCopyPoster: Transferable {
    let shop, copy: String

    static var transferRepresentation: some TransferRepresentation {
        DataRepresentation(exportedContentType: .pdf) { (p: KeyCopyPoster) in
            await Poster.pdf(shop: p.shop.isEmpty ? "goonersPAY" : p.shop, code: p.copy, above: ["Cópia da chave da loja"], below: Wording.keyCopyPaper)
        }
        .suggestedFileName("chave-da-loja.pdf")
    }
}

private enum Poster {
    /// A page with a code, the shop's name and `above` over it, and `below` under it. Drawn as on Android, in dots of 1/150 inch.
    @MainActor static func pdf(shop: String, code text: String, above: [String], below: [String]) -> Data {
        let dot: CGFloat = 72.0 / 150.0
        let code = QRCodeView.render(text)
        return UIGraphicsPDFRenderer(bounds: CGRect(x: 0, y: 0, width: 1240 * dot, height: 1754 * dot)).pdfData { page in
            page.beginPage()
            page.cgContext.scaleBy(x: dot, y: dot)
            func line(_ text: String, at y: CGFloat, size: CGFloat, weight: UIFont.Weight = .regular) {
                var font = UIFont.systemFont(ofSize: size, weight: weight)
                let width = (text as NSString).size(withAttributes: [.font: font]).width
                if width > 1100 { font = font.withSize(size * 1100 / width) } // a long name shrinks to the page
                let drawn = NSAttributedString(string: text, attributes: [.font: font, .foregroundColor: UIColor.black])
                drawn.draw(at: CGPoint(x: 620 - drawn.size().width / 2, y: y - font.ascender)) // y is the baseline
            }
            line(shop, at: 300, size: 84, weight: .bold)
            for (i, words) in above.enumerated() { line(words, at: 400 + 80 * CGFloat(i), size: 52) }
            let top = 390 + 80 * CGFloat(above.count)
            if let code {
                page.cgContext.interpolationQuality = .none // the modules keep their edges
                UIImage(cgImage: code).draw(in: CGRect(x: 220, y: top, width: 800, height: 800))
            }
            for (i, words) in below.enumerated() { line(words, at: top + 900 + 70 * CGFloat(i), size: 40) }
        }
    }
}
