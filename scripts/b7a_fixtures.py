#!/usr/bin/env python3
"""Generate scanned-PDF / mixed-PDF / JPEG fixtures for B7a OCR acceptance.

Runs where pypdf, pypdfium2 and Pillow are installed (the docreader image):

    docker run --rm -v "$PWD":/src -v /tmp/b7a:/out \
        --entrypoint python docker-compose-docreader-1 - /src/scripts/b7a_fixtures.py /out

The text PDF is hand-written with the base-14 Helvetica font (ASCII only), so
no PDF-writing dependency is needed. The scanned PDF is that page rasterized
and saved as an image-only PDF; the mixed PDF merges one text page and one
scanned page so coverage can report text + ocr per page.
"""

import io
import os
import sys

import pypdfium2
from PIL import Image
from pypdf import PdfReader, PdfWriter

LINES = [
    "Hybrid retrieval uses BM25 and vector cosine similarity.",
    "The demo invoice total amount is 300.",
    "Scanned pages must be searchable after vision OCR.",
]


def text_pdf_bytes(lines):
    """Build a one-page PDF with base-14 Helvetica text and a valid xref."""
    content = ["BT", "/F1 22 Tf", "72 760 Td"]
    for index, line in enumerate(lines):
        if index:
            content.append("0 -34 Td")
        escaped = line.replace("\\", "\\\\").replace("(", "\\(").replace(")", "\\)")
        content.append(f"({escaped}) Tj")
    content.append("ET")
    stream = "\n".join(content).encode("ascii")
    objects = [
        b"<< /Type /Catalog /Pages 2 0 R >>",
        b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
        b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] "
        b"/Resources << /Font << /F1 5 0 R >> >> /Contents 4 0 R >>",
        b"<< /Length " + str(len(stream)).encode() + b" >>\nstream\n" + stream + b"\nendstream",
        b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
    ]
    buffer = io.BytesIO()
    buffer.write(b"%PDF-1.4\n")
    offsets = [0]
    for number, body in enumerate(objects, start=1):
        offsets.append(buffer.tell())
        buffer.write(f"{number} 0 obj\n".encode())
        buffer.write(body)
        buffer.write(b"\nendobj\n")
    xref = buffer.tell()
    buffer.write(f"xref\n0 {len(objects) + 1}\n".encode())
    buffer.write(b"0000000000 65535 f \n")
    for offset in offsets[1:]:
        buffer.write(f"{offset:010d} 00000 n \n".encode())
    buffer.write(
        f"trailer\n<< /Size {len(objects) + 1} /Root 1 0 R >>\nstartxref\n{xref}\n%%EOF\n".encode()
    )
    return buffer.getvalue()


def main():
    out_dir = sys.argv[1] if len(sys.argv) > 1 else "/tmp/b7a"
    os.makedirs(out_dir, exist_ok=True)
    source = text_pdf_bytes(LINES)
    with open(os.path.join(out_dir, "text.pdf"), "wb") as handle:
        handle.write(source)

    document = pypdfium2.PdfDocument(source)
    page = document.get_page(0)
    bitmap = page.render(scale=200 / 72)
    image = bitmap.to_pil().convert("RGB")
    bitmap.close()
    page.close()
    document.close()

    image.save(os.path.join(out_dir, "scanned.pdf"), "PDF", resolution=170)
    image.save(os.path.join(out_dir, "scanned.jpg"), "JPEG", quality=85)

    writer = PdfWriter()
    writer.append(PdfReader(io.BytesIO(source)))
    writer.append(PdfReader(os.path.join(out_dir, "scanned.pdf")))
    with open(os.path.join(out_dir, "mixed.pdf"), "wb") as handle:
        writer.write(handle)

    sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
    import b7a_office_fixtures as office

    with open(os.path.join(out_dir, "scanned.jpg"), "rb") as handle:
        slide_image = handle.read()
    office_docs = {
        "textbox.docx": office.textbox_docx(),
        "media.xlsx": office.media_xlsx(),
        "chart.pptx": office.chart_pptx(),
        "smartart.pptx": office.smartart_pptx(),
        "image_slide.pptx": office.image_slide_pptx(slide_image),
    }
    for name, payload in office_docs.items():
        with open(os.path.join(out_dir, name), "wb") as handle:
            handle.write(payload)

    print(
        "fixtures written to %s: text.pdf scanned.pdf mixed.pdf scanned.jpg %s"
        % (out_dir, " ".join(sorted(office_docs)))
    )


if __name__ == "__main__":
    main()
