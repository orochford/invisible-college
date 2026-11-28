"""Pasted-path parsing and saved file names."""

from dixie.sources import missing_hint, parse_targets
from dixie.filenames import safe_name, unique_path



def test_parse_targets_handles_what_terminals_paste(tmp_path):
    f = tmp_path / "UAP notes 2024.pdf"
    f.write_text("x")
    g = tmp_path / "other.txt"
    g.write_text("y")
    escaped = str(f).replace(" ", "\\ ")
    for raw in [str(f), f"'{f}'", f'"{f}"', escaped, "file://" + str(f).replace(" ", "%20"), f"  {f}  "]:
        assert parse_targets(raw) == ([str(f)], []), raw
    assert parse_targets(f"'{f}' '{g}' #uap #Hearings") == ([str(f), str(g)], ["uap", "Hearings"])
    assert parse_targets("https://example.org/a?b=1 #web") == (["https://example.org/a?b=1"], ["web"])
    assert parse_targets("#only") == ([], ["only"])


def test_missing_hint_spots_laptop_paths():
    assert "not on this machine" in missing_hint("/Users/me/Downloads/x.pdf")
    assert "not on this machine" in missing_hint("C:\\Users\\me\\x.pdf")
    assert missing_hint("/nope/x.pdf").startswith("no such file")


def test_safe_name():
    assert safe_name("../../etc/passwd") == "passwd"
    assert safe_name("C:\\evil\\a.pdf") == "a.pdf"
    assert safe_name("\x00.") == "upload"


def test_unique_path(tmp_path):
    assert unique_path(tmp_path, "a.pdf") == tmp_path / "a.pdf"
    (tmp_path / "a.pdf").write_text("x")
    (tmp_path / "a (1).pdf").write_text("x")
    assert unique_path(tmp_path, "a.pdf") == tmp_path / "a (2).pdf"
