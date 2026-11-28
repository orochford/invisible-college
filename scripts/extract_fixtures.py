"""Write the Office/EPUB/HTML fixtures under internal/extract/testdata that the Go extractors are tested on.

The library holds no DOCX or PPTX files, so these are built with python-docx, python-pptx and openpyxl (and an
EPUB by hand) to exercise what the readers treat specially: heading styles, tables with spans and vertical
merges, hyperlinks, tracked insertions, line/page breaks, speaker notes, group shapes, date and duration
formats, floats, booleans, inline strings, sheet dimensions, the 40-character chapter floor, <p/>, text loose
in <body>, nav documents and percent-encoded hrefs. Deterministic: run it again and the files are the same.

    .venv/bin/python scripts/extract_fixtures.py
"""
import datetime as dt
import zipfile
from pathlib import Path

OUT = Path(__file__).resolve().parent.parent / "internal" / "extract" / "testdata"
FIXED = dt.datetime(2021, 3, 4, 5, 6, 7)


def fixed_zip(path: Path) -> None:
    """Rewrite a zip with fixed timestamps so the fixture bytes do not change between runs."""
    with zipfile.ZipFile(path) as z:
        items = [(i, z.read(i.filename)) for i in z.infolist()]
    with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as z:
        for info, data in items:
            zi = zipfile.ZipInfo(info.filename, date_time=(2021, 3, 4, 5, 6, 8))
            zi.compress_type = zipfile.ZIP_STORED if info.filename == "mimetype" else zipfile.ZIP_DEFLATED
            z.writestr(zi, data)


def docx() -> None:
    import docx
    from docx.oxml.ns import qn
    from docx.oxml import OxmlElement
    from docx.enum.text import WD_BREAK

    d = docx.Document()
    cp = d.core_properties
    cp.title, cp.author, cp.last_modified_by = "  Fixture Report  ", "A. Writer", "B. Editor"
    cp.created, cp.modified = FIXED, FIXED + dt.timedelta(days=1)
    d.add_heading("Findings", level=1)
    d.add_paragraph("The first para-\ngraph has a hyphen across a line and trailing spaces.   ")
    p = d.add_paragraph("Tab\there, ")
    r = p.add_run("break")
    r.add_break()
    r.add_text("after line break")
    r.add_break(WD_BREAK.PAGE)
    r.add_text(" after page break")
    # a hyperlink with its own run, and a tracked insertion (python-docx does not read w:ins)
    hl = OxmlElement("w:hyperlink")
    hl.set(qn("r:id"), "rIdX")
    hr = OxmlElement("w:r")
    ht = OxmlElement("w:t")
    ht.text = " linked text"
    hr.append(ht)
    hl.append(hr)
    p._p.append(hl)
    ins = OxmlElement("w:ins")
    ir = OxmlElement("w:r")
    it = OxmlElement("w:t")
    it.text = " INSERTED"
    ir.append(it)
    ins.append(ir)
    p._p.append(ins)
    nb = OxmlElement("w:r")
    nb.append(OxmlElement("w:noBreakHyphen"))
    t2 = OxmlElement("w:t")
    t2.text = "dash"
    nb.append(t2)
    p._p.append(nb)
    d.add_heading("Sub heading", level=2)
    d.add_paragraph("   ")
    d.add_paragraph("Quoted", style="Quote")
    d.add_paragraph("Title style is not a heading", style="Title")
    for i in range(60):
        d.add_paragraph(f"Filler paragraph {i}: " + "lorem ipsum dolor sit amet " * 4)
    t = d.add_table(rows=3, cols=3)
    t.cell(0, 0).text, t.cell(0, 1).text, t.cell(0, 2).text = "Date", "Place", "Notes"
    t.cell(1, 0).text, t.cell(1, 2).text = "1952", "two\nlines"
    a = t.cell(1, 0).merge(t.cell(2, 0))      # vertical merge
    t.cell(1, 1).merge(t.cell(1, 2))           # horizontal span
    t.cell(2, 1).text = " Washington "
    t.cell(2, 2).text = "radar"
    t2 = d.add_table(rows=1, cols=2)
    t2.cell(0, 0).text = "Second"
    path = OUT / "sample.docx"
    d.save(path)
    fixed_zip(path)

    e = docx.Document()     # no title: the file name is used; no author
    e.core_properties.title = ""
    e.core_properties.author = ""
    e.core_properties.created = FIXED
    e.add_paragraph("Only a paragraph.")
    path = OUT / "untitled.docx"
    e.save(path)
    fixed_zip(path)


def pptx() -> None:
    from pptx import Presentation
    from pptx.util import Inches

    prs = Presentation()
    prs.core_properties.title = "Fixture Deck"
    prs.core_properties.author = "C. Presenter"
    prs.core_properties.created = FIXED
    s = prs.slides.add_slide(prs.slide_layouts[0])
    s.shapes.title.text = "Opening"
    s.placeholders[1].text = "Subtitle line one\nline two"
    s.notes_slide.notes_text_frame.text = "Speaker notes here."
    s2 = prs.slides.add_slide(prs.slide_layouts[5])
    s2.shapes.title.text = "Shapes"
    tb = s2.shapes.add_textbox(Inches(1), Inches(2), Inches(4), Inches(1))
    tf = tb.text_frame
    tf.text = "Box text"
    para = tf.add_paragraph()
    para.text = "with a\vsoft break"
    g = s2.shapes.add_group_shape()
    g.shapes.add_textbox(Inches(1), Inches(4), Inches(2), Inches(1)).text_frame.text = "inside group"
    tbl = s2.shapes.add_table(2, 2, Inches(5), Inches(2), Inches(3), Inches(1)).table
    tbl.cell(0, 0).text = "table cell"
    prs.slides.add_slide(prs.slide_layouts[6])     # blank slide
    s4 = prs.slides.add_slide(prs.slide_layouts[1])
    s4.shapes.title.text = "  Padded title  "
    s4.notes_slide.notes_text_frame.text = "   "
    path = OUT / "sample.pptx"
    prs.save(path)
    fixed_zip(path)


def xlsx() -> None:
    import openpyxl

    wb = openpyxl.Workbook()
    wb.properties.title = "Fixture Book"
    wb.properties.creator = "D. Counter"
    wb.properties.created = FIXED
    wb.properties.modified = FIXED
    ws = wb.active
    ws.title = "Data"
    ws.append(["id", "date", "value", "flag", "note"])
    ws.append([1, dt.datetime(1952, 7, 19, 21, 40), 1.5, True, "first"])
    ws.append([2, dt.date(1947, 6, 24), 1e16, False, None])
    ws.append([3, dt.time(12, 30, 15), 0.1 + 0.2, None, "  spaced  "])
    ws.append([])
    ws.append([None, None, None, None, None])
    ws.append([4, dt.timedelta(hours=27, minutes=5), -0.0, 12345678901234567890, "=formula text"])
    ws["B7"].number_format = "[h]:mm:ss"
    ws.append([5, 45000.5, 1e-7, 3.0, "tab\tin"])
    ws["B8"].number_format = "yyyy-mm-dd hh:mm"
    ws.append([6, 30, 2.5, 7, "x"])
    ws["B9"].number_format = '"Day" 0'           # quoted literal: not a date
    ws["C9"].number_format = "0.00_);[Red](0.00)"
    ws["G12"] = "far cell"
    ws2 = wb.create_sheet("Second sheet")
    for i in range(30):
        ws2.append([f"row {i}", i * 1.25])
    wb.create_sheet("Empty")
    path = OUT / "sample.xlsx"
    wb.save(path)
    fixed_zip(path)


CONTAINER = """<?xml version="1.0"?>
<container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container">
  <rootfiles><rootfile full-path="OEBPS/content.opf" media-type="application/oebps-package+xml"/></rootfiles>
</container>"""

OPF = """<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" version="3.0" unique-identifier="bookid">
  <metadata xmlns:dc="http://purl.org/dc/elements/1.1/" xmlns:opf="http://www.idpf.org/2007/opf">
    <dc:title>Lights Over the Lake</dc:title>
    <dc:creator opf:role="aut">Jane Observer</dc:creator>
    <dc:creator>John Second</dc:creator>
    <dc:identifier id="bookid">urn:uuid:12345678-1234-1234-1234-123456789abc</dc:identifier>
    <dc:identifier opf:scheme="ISBN">978-0-306-40615-7</dc:identifier>
    <dc:date>c. 1974-05-01</dc:date>
    <dc:publisher>  Small &amp; Press  </dc:publisher>
    <dc:language>en</dc:language>
    <dc:description>&lt;p&gt;An &lt;b&gt;account&lt;/b&gt; of sightings.&lt;/p&gt;</dc:description>
    <dc:subject>UFOs</dc:subject><dc:subject>  </dc:subject><dc:subject>Lakes</dc:subject>
    <meta name="calibre:series" content="Night Skies"/>
  </metadata>
  <manifest>
    <item id="nav" href="nav.xhtml" media-type="application/xhtml+xml" properties="nav"/>
    <item id="coverpage" href="cover.xhtml" media-type="application/xhtml+xml" properties="cover"/>
    <item id="c1" href="chap%201.xhtml" media-type="application/xhtml+xml"/>
    <item id="c2" href="text/c2.xhtml" media-type="application/xhtml+xml"/>
    <item id="short" href="short.xhtml" media-type="application/xhtml+xml"/>
    <item id="c3" href="c3.html" media-type="text/html"/>
    <item id="c4" href="c4.xhtml" media-type="application/xhtml+xml"/>
    <item id="css" href="style.css" media-type="text/css"/>
  </manifest>
  <spine>
    <itemref idref="coverpage"/>
    <itemref idref="nav" linear="no"/>
    <itemref idref="c1"/>
    <!-- a comment in the spine -->
    <itemref idref="short"/>
    <itemref idref="c2"/>
    <itemref idref="c3"/>
    <itemref idref="missing"/>
    <itemref idref="c4"/>
  </spine>
</package>"""

XH = """<?xml version="1.0" encoding="utf-8"?>
<!DOCTYPE html>
<html xmlns="http://www.w3.org/1999/xhtml" xmlns:epub="http://www.idpf.org/2007/ops">
<head><title>{title}</title><style>p {{ margin: 0 }}</style></head>
<body>{body}</body>
</html>"""

EPUB_FILES = {
    "OEBPS/nav.xhtml": XH.format(title="Contents", body='<nav epub:type="toc"><h1>Contents</h1><ol><li>One</li><li>Two</li></ol></nav>'
                                 '<p>Text outside the nav element, long enough to count as a chapter of its own.</p>'),
    "OEBPS/cover.xhtml": XH.format(title="Cover", body="<p>This cover page has plenty of text but ebooklib replaces it.</p>"),
    "OEBPS/chap 1.xhtml": XH.format(title="Ignored head title", body=
        "Loose text in body is dropped by ebooklib."
        "<div class='chapter'><h2>Chapter\n  One</h2><p>It was a clear night; the lights hovered over the water for an hour.</p>"
        "<p/>orphan text after an empty paragraph<p>Copyright © 1974 by Jane Observer. ISBN 0-306-40615-2</p>"
        "<ul><li><p>nested paragraph in a list item</p></li></ul><script>var x = '<p>no</p>';</script>"
        "<blockquote>a quoted line</blockquote><pre>  pre   formatted  </pre><h4>small heading</h4></div>"),
    "OEBPS/short.xhtml": XH.format(title="Short", body="<p>Too short.</p>"),
    "OEBPS/text/c2.xhtml": XH.format(title="Two", body=
        "<section><p>No heading in this chapter, so it is labelled by number; it re-joins hyphen-\nated words.</p>"
        "<p>Second paragraph&#160;with&nbsp;entities &amp; marks.</p></section>"),
    "OEBPS/c3.html": "<html><body><h1>Plain HTML item</h1><p>Not application/xhtml+xml, so ebooklib does not treat it as a document.</p></body></html>",
    "OEBPS/c4.xhtml": XH.format(title="Four", body=
        "<div><span>Only spans and divs here, no block elements, so the whole text is used instead.</span>"
        "<div>Second   line\twith  spacing.</div></div>"),
    "OEBPS/style.css": "p { margin: 0 }",
}


def epub() -> None:
    path = OUT / "sample.epub"
    with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as z:
        z.writestr(zipfile.ZipInfo("mimetype", date_time=(2021, 3, 4, 5, 6, 8)), "application/epub+zip")
        for name, data in [("META-INF/container.xml", CONTAINER), ("OEBPS/content.opf", OPF), *EPUB_FILES.items()]:
            z.writestr(zipfile.ZipInfo(name, date_time=(2021, 3, 4, 5, 6, 8)), data)


HTML = {
    "article.html": """<!DOCTYPE html><html><head><title>Head Title</title><script>var a=1;</script></head>
<body><nav><h1>Site nav</h1><ul><li>Home</li></ul></nav><article><h1>The  Headline</h1>
<p>First paragraph with <a href="#">a link</a> and <b>bold</b>.</p><p>Second para-
graph.</p><p></p><li>loose list item</li><table><tr><td>cell</td></tr></table></article></body></html>""",
    "fragment.htm": """<div><h3>Fragment heading</h3><p>a</p><p>b</p></div>""",
    "nohead_blocks.html": """<div>just a div</div><span> and a span</span>""",
    "withhead_noblocks.html": """<title>The title</title><div>div text only</div>""",
    "xmldecl.html": """<?xml version="1.0"?><html><head><title>T</title></head><body>body text<div>no blocks</div></body></html>""",
    "selfclose.html": """<html><body><p/>after empty p<p>real</p><title/><h2/>tail<h3>Real heading</h3></body></html>""",
    "noscript.html": """<html><body><noscript><p>enable js</p></noscript><p>content</p></body></html>""",
    "quirks.html": """<p>para with table<table><tr><td>in table</td></tr></table>after</p><p>next</p>""",
    "empty.html": "",
    "bom.html": "﻿<html><body><p>bom para</p></body></html>",
    "nested.html": """<html><body><ol><li>one<ul><li>inner</li></ul></li></ol><blockquote><p>quoted para</p></blockquote></body></html>""",
    "lone_cr.html": "<p>old\rmac\r\nline</p>",
}

TEXT = {
    "notes.md": "\n  #   Markdown Title  \n\nSome text-\nwith a hyphen.\n\n\n\nAnd   \nspaces.\r\nCRLF line\rCR line",
    "plain.txt": "no title here\n\n\n\nsecond   \t\nthird",
    "bad_utf8.txt": b"caf\xc3\xa9 and broken \xe2\x82 bytes \xff end".decode("latin-1"),
    "hash_no_space.md": "#NotATitle\ntext",
}


def html_and_text() -> None:
    d = OUT / "html"
    d.mkdir(exist_ok=True)
    for name, body in HTML.items():
        (d / name).write_bytes(body.encode("utf-8"))
    for name, body in TEXT.items():
        data = body.encode("latin-1") if name == "bad_utf8.txt" else body.encode("utf-8")
        (d / name).write_bytes(data)


if __name__ == "__main__":
    OUT.mkdir(parents=True, exist_ok=True)
    docx()
    pptx()
    xlsx()
    epub()
    html_and_text()
    print("wrote", sorted(p.name for p in OUT.iterdir()))
