"""Gematria and isopsephy: an example Dixie plugin.

A plugin is any .py file in a profile's plugins/ folder (or ~/.config/dixie/plugins/). It registers
tools with the @tool decorator; grant them to agents by name in profile.toml or the Agents tab.
"""
import unicodedata

from dixie.tools import ToolContext, ToolError, tool

HEBREW = {"א": 1, "ב": 2, "ג": 3, "ד": 4, "ה": 5, "ו": 6, "ז": 7, "ח": 8, "ט": 9, "י": 10, "כ": 20, "ך": 20,
          "ל": 30, "מ": 40, "ם": 40, "נ": 50, "ן": 50, "ס": 60, "ע": 70, "פ": 80, "ף": 80, "צ": 90, "ץ": 90,
          "ק": 100, "ר": 200, "ש": 300, "ת": 400}
HEBREW_FINALS_GADOL = {"ך": 500, "ם": 600, "ן": 700, "ף": 800, "ץ": 900}
GREEK = {"α": 1, "β": 2, "γ": 3, "δ": 4, "ε": 5, "ϛ": 6, "ϝ": 6, "ζ": 7, "η": 8, "θ": 9, "ι": 10, "κ": 20,
         "λ": 30, "μ": 40, "ν": 50, "ξ": 60, "ο": 70, "π": 80, "ϙ": 90, "ϟ": 90, "ρ": 100, "σ": 200, "ς": 200,
         "τ": 300, "υ": 400, "φ": 500, "χ": 600, "ψ": 700, "ω": 800, "ϡ": 900}

SYSTEMS = ["hebrew_standard", "hebrew_gadol", "hebrew_katan", "greek_isopsephy", "english_ordinal",
           "english_reduction"]


def _strip_marks(text: str) -> str:
    """Remove niqqud, cantillation and Greek accents/breathings, keeping base letters."""
    return "".join(c for c in unicodedata.normalize("NFD", text) if not unicodedata.combining(c))


def _reduce(n: int) -> int:
    while n > 9:
        n = sum(int(d) for d in str(n))
    return n


def compute(text: str, system: str) -> tuple[int, list[tuple[str, int]]]:
    base = _strip_marks(text).lower()
    letters: list[tuple[str, int]] = []
    for ch in base:
        if system == "hebrew_standard" and ch in HEBREW:
            letters.append((ch, HEBREW[ch]))
        elif system == "hebrew_gadol" and ch in HEBREW:
            letters.append((ch, HEBREW_FINALS_GADOL.get(ch, HEBREW[ch])))
        elif system == "hebrew_katan" and ch in HEBREW:
            v = HEBREW[ch]
            letters.append((ch, int(str(v)[0])))
        elif system == "greek_isopsephy" and ch in GREEK:
            letters.append((ch, GREEK[ch]))
        elif system == "english_ordinal" and "a" <= ch <= "z":
            letters.append((ch, ord(ch) - 96))
        elif system == "english_reduction" and "a" <= ch <= "z":
            letters.append((ch, _reduce(ord(ch) - 96)))
    return sum(v for _, v in letters), letters


@tool("gematria", "Compute Hebrew gematria (standard, gadol with final-letter values, katan), Greek isopsephy, "
      "or English ordinal/reduction values for words or phrases, with a letter-by-letter breakdown.",
      {"text": {"type": "string", "description": "One or more words; separate phrases with ';' to compare"},
       "systems": {"type": "array", "items": {"type": "string", "enum": SYSTEMS},
                   "description": "Default: every system that matches the script"}},
      ["text"], summary_keys=("text", "systems"))
async def gematria(ctx: ToolContext, text: str, systems: list[str] | None = None) -> str:
    phrases = [p.strip() for p in text.split(";") if p.strip()]
    if not phrases:
        raise ToolError("no text given")
    out = []
    for phrase in phrases:
        base = _strip_marks(phrase).lower()
        auto = []
        if any(c in HEBREW for c in base):
            auto += ["hebrew_standard", "hebrew_gadol", "hebrew_katan"]
        if any(c in GREEK for c in base):
            auto.append("greek_isopsephy")
        if any("a" <= c <= "z" for c in base):
            auto += ["english_ordinal", "english_reduction"]
        rows = []
        for system in systems or auto:
            total, letters = compute(phrase, system)
            if letters:
                breakdown = " + ".join(f"{c}={v}" for c, v in letters)
                rows.append(f"  {system}: {total}  (reduced {_reduce(total)})  [{breakdown}]")
        out.append(f"{phrase}\n" + ("\n".join(rows) if rows else "  no letters in the chosen systems"))
    return "\n\n".join(out)
