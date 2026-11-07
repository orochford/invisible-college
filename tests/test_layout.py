"""Single-pane layout by default: F1 shows the chat at full width, tab keys show a tab at full width;
ctrl+b shows both and is remembered."""
from dixie.app import DixieApp


async def test_single_and_split_layout(dsn):
    app = DixieApp(dsn=dsn)
    async with app.run_test(size=(160, 50)) as pilot:
        await pilot.pause()
        main, side, chat = app.query_one("#main"), app.query_one("#side"), app.query_one("#chat")
        assert main.has_class("-chat-only") and side.region.width == 0 and chat.region.width > 150
        await pilot.press("f8")
        await pilot.pause()
        assert main.has_class("-side-only") and chat.region.width == 0 and side.region.width > 150
        await pilot.press("f1")
        await pilot.pause()
        assert main.has_class("-chat-only") and side.region.width == 0
        await pilot.press("ctrl+b")
        await pilot.pause()
        assert not main.has_class("-chat-only") and not main.has_class("-side-only")
        assert chat.region.width > 0 and side.region.width > 0
        await pilot.press("f8")
        await pilot.pause()
        assert chat.region.width > 0                      # split stays split
        assert await app.repo.get_setting("layout") == "split"
