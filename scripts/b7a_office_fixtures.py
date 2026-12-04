#!/usr/bin/env python3
"""Build minimal Office packages that exercise the B7a-2 media paths.

Pure stdlib so the same builders work on the host (probe) and inside the
docreader image (acceptance fixtures):

  textbox.docx     w:drawing > w:txbxContent with a unique marker
  media.xlsx       one xdr:pic plus one chart with series data
  chart.pptx       slide text plus a chart relationship
  smartart.pptx    slide with a dgm:relIds diagram
  image_slide.pptx one full-page p:pic and no slide text (needs JPEG bytes)

The XML is trimmed to what docreader reads; these are fixtures, not Office
round-trip samples.
"""

import io
import zipfile

NS = {
    "w": "http://schemas.openxmlformats.org/wordprocessingml/2006/main",
    "r": "http://schemas.openxmlformats.org/officeDocument/2006/relationships",
    "p": "http://schemas.openxmlformats.org/presentationml/2006/main",
    "a": "http://schemas.openxmlformats.org/drawingml/2006/main",
    "c": "http://schemas.openxmlformats.org/drawingml/2006/chart",
    "dgm": "http://schemas.openxmlformats.org/drawingml/2006/diagram",
    "wp": "http://schemas.openxmlformats.org/drawingml/2006/wordprocessingDrawing",
    "wps": "http://schemas.microsoft.com/office/word/2010/wordprocessingShape",
    "xdr": "http://schemas.openxmlformats.org/drawingml/2006/spreadsheetDrawing",
    "sm": "http://schemas.openxmlformats.org/spreadsheetml/2006/main",
    "rel": "http://schemas.openxmlformats.org/package/2006/relationships",
}

CONTENT_TYPES = """<?xml version="1.0" encoding="UTF-8"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
  <Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
  <Default Extension="xml" ContentType="application/xml"/>
  <Default Extension="png" ContentType="image/png"/>
  <Default Extension="jpg" ContentType="image/jpeg"/>
  <Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/>
  <Override PartName="/xl/workbook.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.sheet.main+xml"/>
  <Override PartName="/xl/worksheets/sheet1.xml" ContentType="application/vnd.openxmlformats-officedocument.spreadsheetml.worksheet+xml"/>
  <Override PartName="/xl/drawings/drawing1.xml" ContentType="application/vnd.openxmlformats-officedocument.drawing+xml"/>
  <Override PartName="/xl/charts/chart1.xml" ContentType="application/vnd.openxmlformats-officedocument.drawingml.chart+xml"/>
  <Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/>
  <Override PartName="/ppt/slides/slide1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slide+xml"/>
  <Override PartName="/ppt/charts/chart1.xml" ContentType="application/vnd.openxmlformats-officedocument.drawingml.chart+xml"/>
  <Override PartName="/ppt/diagrams/data1.xml" ContentType="application/vnd.openxmlformats-officedocument.drawingml.diagramData+xml"/>
</Types>
"""

ROOT_RELS = """<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships">
  <Relationship Id="rId1" Type="{type}" Target="{target}"/>
</Relationships>
"""

TINY_PNG = bytes.fromhex(
    "89504e470d0a1a0a0000000d4948445200000001000000010802000000907753"
    "de0000000c4944415408d763f8ffff3f0005fe02fea735d98a0000000049454e"
    "44ae426082"
)

CHART = """<?xml version="1.0" encoding="UTF-8"?>
<c:chartSpace xmlns:c="{c}" xmlns:a="{a}">
  <c:chart>
    <c:title><c:tx><c:rich><a:p><a:r><a:t>Quarterly revenue</a:t></a:r></a:p></c:rich></c:tx></c:title>
    <c:plotArea><c:barChart><c:ser>
      <c:tx><c:v>Revenue</c:v></c:tx>
      <c:cat><c:strRef><c:strCache>
        <c:pt idx="0"><c:v>Q1</c:v></c:pt>
        <c:pt idx="1"><c:v>Q2</c:v></c:pt>
      </c:strCache></c:strRef></c:cat>
      <c:val><c:numRef><c:numCache>
        <c:pt idx="0"><c:v>120</c:v></c:pt>
        <c:pt idx="1"><c:v>150</c:v></c:pt>
      </c:numCache></c:numRef></c:val>
    </c:ser></c:barChart></c:plotArea>
  </c:chart>
</c:chartSpace>
""".format(c=NS["c"], a=NS["a"])


def zip_bytes(parts):
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w", zipfile.ZIP_DEFLATED) as archive:
        for name, content in parts.items():
            archive.writestr(name, content)
    return buffer.getvalue()


def textbox_docx(marker="Boxed approval code is ZX-77"):
    document = """<?xml version="1.0" encoding="UTF-8"?>
<w:document xmlns:w="{w}" xmlns:r="{r}" xmlns:a="{a}" xmlns:wp="{wp}" xmlns:wps="{wps}">
  <w:body>
    <w:p><w:r><w:t>Invoice summary</w:t></w:r></w:p>
    <w:p><w:r><w:drawing><wp:inline><a:graphic><a:graphicData uri="http://schemas.microsoft.com/office/word/2010/wordprocessingShape">
      <wps:wsp><wps:txbx><w:txbxContent>
        <w:p><w:r><w:t>{marker}</w:t></w:r></w:p>
      </w:txbxContent></wps:txbx></wps:wsp>
    </a:graphicData></a:graphic></wp:inline></w:drawing></w:r></w:p>
  </w:body>
</w:document>
""".format(w=NS["w"], r=NS["r"], a=NS["a"], wp=NS["wp"], wps=NS["wps"], marker=marker)
    return zip_bytes({
        "[Content_Types].xml": CONTENT_TYPES,
        "_rels/.rels": ROOT_RELS.format(type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument", target="word/document.xml"),
        "word/document.xml": document,
    })


def media_xlsx():
    workbook = """<?xml version="1.0" encoding="UTF-8"?>
<workbook xmlns="{sm}" xmlns:r="{r}"><sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets></workbook>
""".format(sm=NS["sm"], r=NS["r"])
    workbook_rels = """<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="{rel}"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/worksheet" Target="worksheets/sheet1.xml"/></Relationships>
""".format(rel=NS["rel"])
    sheet = """<?xml version="1.0" encoding="UTF-8"?>
<worksheet xmlns="{sm}" xmlns:r="{r}"><sheetData>
  <row r="1"><c r="A1" t="inlineStr"><is><t>区域</t></is></c><c r="B1" t="inlineStr"><is><t>金额</t></is></c></row>
  <row r="2"><c r="A2" t="inlineStr"><is><t>华东</t></is></c><c r="B2"><v>100</v></c></row>
</sheetData><drawing r:id="rId1"/></worksheet>
""".format(sm=NS["sm"], r=NS["r"])
    sheet_rels = """<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="{rel}"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/drawing" Target="../drawings/drawing1.xml"/></Relationships>
""".format(rel=NS["rel"])
    drawing = """<?xml version="1.0" encoding="UTF-8"?>
<xdr:wsDr xmlns:xdr="{xdr}" xmlns:a="{a}" xmlns:c="{c}" xmlns:r="{r}">
  <xdr:pic><xdr:blipFill><a:blip r:embed="rId1"/></xdr:blipFill></xdr:pic>
  <xdr:graphicFrame><a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/chart"><c:chart r:id="rId2"/></a:graphicData></a:graphic></xdr:graphicFrame>
</xdr:wsDr>
""".format(xdr=NS["xdr"], a=NS["a"], c=NS["c"], r=NS["r"])
    drawing_rels = """<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="{rel}">
  <Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="../media/image1.png"/>
  <Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/chart" Target="../charts/chart1.xml"/>
</Relationships>
""".format(rel=NS["rel"])
    return zip_bytes({
        "[Content_Types].xml": CONTENT_TYPES,
        "_rels/.rels": ROOT_RELS.format(type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument", target="xl/workbook.xml"),
        "xl/workbook.xml": workbook,
        "xl/_rels/workbook.xml.rels": workbook_rels,
        "xl/worksheets/sheet1.xml": sheet,
        "xl/worksheets/_rels/sheet1.xml.rels": sheet_rels,
        "xl/drawings/drawing1.xml": drawing,
        "xl/drawings/_rels/drawing1.xml.rels": drawing_rels,
        "xl/media/image1.png": TINY_PNG,
        "xl/charts/chart1.xml": CHART,
    })


def _presentation(payload):
    presentation = """<?xml version="1.0" encoding="UTF-8"?>
<p:presentation xmlns:p="{p}" xmlns:r="{r}"><p:sldIdLst><p:sldId id="256" r:id="rId1"/></p:sldIdLst><p:sldSz cx="12192000" cy="6858000"/></p:presentation>
""".format(p=NS["p"], r=NS["r"])
    presentation_rels = """<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="{rel}"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide1.xml"/></Relationships>
""".format(rel=NS["rel"])
    slide_rels = """<?xml version="1.0" encoding="UTF-8"?>
<Relationships xmlns="{rel}">{payload}</Relationships>
""".format(rel=NS["rel"], payload=payload)
    return presentation, presentation_rels, slide_rels


def chart_pptx():
    presentation, presentation_rels, slide_rels = _presentation(
        '<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/chart" Target="../charts/chart1.xml"/>'
    )
    slide = """<?xml version="1.0" encoding="UTF-8"?>
<p:sld xmlns:p="{p}" xmlns:a="{a}" xmlns:c="{c}" xmlns:r="{r}"><p:cSld><p:spTree>
  <p:sp><p:nvSpPr><p:cNvPr id="2" name="Title 1"/><p:cNvSpPr/><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>
    <p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:r><a:t>Revenue review</a:t></a:r></a:p></p:txBody></p:sp>
  <p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="3" name="Chart 1"/><p:cNvGraphicFramePr/><p:nvPr/></p:nvGraphicFramePr>
    <p:xfrm><a:off x="0" y="0"/><a:ext cx="9144000" cy="5143500"/></p:xfrm>
    <a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/chart"><c:chart r:id="rId2"/></a:graphicData></a:graphic></p:graphicFrame>
</p:spTree></p:cSld></p:sld>
""".format(p=NS["p"], a=NS["a"], c=NS["c"], r=NS["r"])
    return zip_bytes({
        "[Content_Types].xml": CONTENT_TYPES,
        "_rels/.rels": ROOT_RELS.format(type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument", target="ppt/presentation.xml"),
        "ppt/presentation.xml": presentation,
        "ppt/_rels/presentation.xml.rels": presentation_rels,
        "ppt/slides/slide1.xml": slide,
        "ppt/slides/_rels/slide1.xml.rels": slide_rels,
        "ppt/charts/chart1.xml": CHART,
    })


def smartart_pptx():
    presentation, presentation_rels, slide_rels = _presentation(
        '<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/diagramData" Target="../diagrams/data1.xml"/>'
    )
    slide = """<?xml version="1.0" encoding="UTF-8"?>
<p:sld xmlns:p="{p}" xmlns:a="{a}" xmlns:dgm="{dgm}" xmlns:r="{r}"><p:cSld><p:spTree>
  <p:sp><p:nvSpPr><p:cNvPr id="2" name="Title 1"/><p:cNvSpPr/><p:nvPr><p:ph type="title"/></p:nvPr></p:nvSpPr>
    <p:txBody><a:bodyPr/><a:lstStyle/><a:p><a:r><a:t>Approval flow</a:t></a:r></a:p></p:txBody></p:sp>
  <p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="3" name="Diagram 1"/><p:cNvGraphicFramePr/><p:nvPr/></p:nvGraphicFramePr>
    <a:graphic><a:graphicData uri="http://schemas.openxmlformats.org/drawingml/2006/diagram"><dgm:relIds r:dm="rId2"/></a:graphicData></a:graphic></p:graphicFrame>
</p:spTree></p:cSld></p:sld>
""".format(p=NS["p"], a=NS["a"], dgm=NS["dgm"], r=NS["r"])
    diagram = """<?xml version="1.0" encoding="UTF-8"?>
<dgm:dataModel xmlns:dgm="{dgm}" xmlns:a="{a}"><dgm:ptLst>
  <dgm:pt modelId="1"><dgm:t><a:p><a:r><a:t>Risk review</a:t></a:r></a:p></dgm:t></dgm:pt>
  <dgm:pt modelId="2"><dgm:t><a:p><a:r><a:t>Finance sign-off</a:t></a:r></a:p></dgm:t></dgm:pt>
</dgm:ptLst></dgm:dataModel>
""".format(dgm=NS["dgm"], a=NS["a"])
    return zip_bytes({
        "[Content_Types].xml": CONTENT_TYPES,
        "_rels/.rels": ROOT_RELS.format(type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument", target="ppt/presentation.xml"),
        "ppt/presentation.xml": presentation,
        "ppt/_rels/presentation.xml.rels": presentation_rels,
        "ppt/slides/slide1.xml": slide,
        "ppt/slides/_rels/slide1.xml.rels": slide_rels,
        "ppt/diagrams/data1.xml": diagram,
    })


def image_slide_pptx(image_bytes):
    presentation, presentation_rels, slide_rels = _presentation(
        '<Relationship Id="rId2" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/image" Target="../media/image1.jpg"/>'
    )
    slide = """<?xml version="1.0" encoding="UTF-8"?>
<p:sld xmlns:p="{p}" xmlns:a="{a}" xmlns:r="{r}"><p:cSld><p:spTree>
  <p:pic><p:nvPicPr><p:cNvPr id="2" name="Picture 1"/><p:cNvPicPr/><p:nvPr/></p:nvPicPr>
    <p:blipFill><a:blip r:embed="rId2"/></p:blipFill>
    <p:spPr><a:xfrm><a:off x="0" y="0"/><a:ext cx="12192000" cy="6858000"/></a:xfrm></p:spPr></p:pic>
</p:spTree></p:cSld></p:sld>
""".format(p=NS["p"], a=NS["a"], r=NS["r"])
    return zip_bytes({
        "[Content_Types].xml": CONTENT_TYPES,
        "_rels/.rels": ROOT_RELS.format(type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument", target="ppt/presentation.xml"),
        "ppt/presentation.xml": presentation,
        "ppt/_rels/presentation.xml.rels": presentation_rels,
        "ppt/slides/slide1.xml": slide,
        "ppt/slides/_rels/slide1.xml.rels": slide_rels,
        "ppt/media/image1.jpg": image_bytes,
    })
