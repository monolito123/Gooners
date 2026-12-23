import CoreImage
import CoreImage.CIFilterBuiltins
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
        DataRepresentation(exportedContentType: .pdf) { (poster: CounterPoster) in await poster.pdf() }.suggestedFileName("pix-do-balcao.pdf")
    }

    /// Drawn as on Android, in dots of 1/150 inch.
    @MainActor private func pdf() -> Data {
        let dot: CGFloat = 72.0 / 150.0
        let code = QRCodeView.render(brCode)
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
            line("Pague com Pix", at: 400, size: 52)
            if let code {
                page.cgContext.interpolationQuality = .none // the modules keep their edges
                UIImage(cgImage: code).draw(in: CGRect(x: 220, y: 470, width: 800, height: 800))
            }
            line("Leia o código no app do seu banco e digite o valor.", at: 1370, size: 40)
        }
    }
}
