"""Local transcription: DIXIE_ASR_MODEL=faster-whisper/<size> runs Whisper on this machine, silence skipped."""
import struct


async def test_local_asr_route(monkeypatch):
    from dixie import media
    seen = {}

    def fake_local(pcm, size):
        seen["size"] = size
        return [(0.0, "Tally ho, two objects")]
    monkeypatch.setattr(media, "ASR_MODEL", "faster-whisper/small")
    monkeypatch.setattr(media, "transcribe_local", fake_local)
    loud = struct.pack("<" + "h" * 16000, *([3000, -3000] * 8000))
    assert await media.transcribe_pcm(loud) == [(0.0, "Tally ho, two objects")] and seen["size"] == "small"
    assert await media.transcribe_pcm(b"\x00\x00" * 16000) == []           # silence: not even loaded
    assert media.asr_label() == "local Whisper small"
