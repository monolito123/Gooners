// A QR code as an SVG in the page, made by the library in vendor/qrcode.js, which the page loads first.

export function qr(text) {
  const box = document.createElement('div');
  box.className = 'qr';
  box.setAttribute('role', 'img');
  box.setAttribute('aria-label', 'QR Code');
  if (!globalThis.qrcode) return box;
  const q = globalThis.qrcode(0, 'M');
  globalThis.qrcode.stringToBytes = (s) => Array.from(new TextEncoder().encode(s));
  q.addData(text, 'Byte');
  q.make();
  const svg = new DOMParser().parseFromString(q.createSvgTag({ cellSize: 4, margin: 2, scalable: true }), 'image/svg+xml').documentElement;
  box.append(document.importNode(svg, true));
  return box;
}
