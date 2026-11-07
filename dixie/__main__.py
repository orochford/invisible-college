from __future__ import annotations

import argparse
import os
import shutil


def choose_colors(requested: str | None) -> str:
    """Pick Textual's colour system before Textual is imported.

    SSH sessions often advertise TERM=xterm with no COLORTERM, which makes Textual fall back to 16 colours:
    themes then collapse to grey on black. Almost every terminal in use today renders truecolor, so 'auto'
    upgrades plain xterm/screen/tmux sessions to truecolor. Force 256 or 16 colours with --colors.
    """
    choice = (requested or os.getenv("DIXIE_COLORS") or "auto").lower()
    mapping = {"truecolor": "truecolor", "24bit": "truecolor", "256": "256", "16": "standard", "standard": "standard"}
    if choice in mapping:
        return mapping[choice]
    term = os.getenv("TERM", "")
    if os.getenv("COLORTERM", "").lower() in ("truecolor", "24bit") or "direct" in term:
        return "truecolor"
    if term in ("linux", "dumb", "vt100", "vt220"):
        return "auto"
    if "256color" in term:
        return "truecolor"   # 256-colour TERMs are almost always truecolor-capable emulators too
    return "truecolor"


def main() -> None:
    import sys
    from .cli import COMMANDS
    argv = sys.argv[1:]
    words = [w for i, w in enumerate(argv) if not w.startswith("-") and (i == 0 or argv[i - 1] not in ("-p", "--profile"))]
    if words and words[0] in COMMANDS:
        from .cli import main as cli_main
        raise SystemExit(cli_main(argv))
    parser = argparse.ArgumentParser(prog="dixie", description="Dixie Flatline agent harness. Headless jobs: "
                                     "dixie import|fetch|research --help")
    parser.add_argument("--profile", "-p", help="profile (instance) to run, e.g. esoteric")
    parser.add_argument("--list-profiles", action="store_true", help="list available profiles")
    parser.add_argument("--new-profile", metavar="NAME", help="create ~/.config/dixie/profiles/NAME")
    parser.add_argument("--colors", choices=["auto", "truecolor", "256", "16"],
                        help="colour depth (default auto: truecolor unless the terminal is a bare console)")
    parser.add_argument("--from", dest="template", default="esoteric",
                        help="template profile for --new-profile (default: esoteric)")
    args = parser.parse_args()

    from .profile import USER_PROFILES, find_profile_dir, list_profiles, load_profile

    if args.list_profiles:
        print("flatline  (built in: the stock Dixie instance)")
        for name, path in list_profiles():
            print(f"{name:9} {path}")
        return
    if args.new_profile:
        src = find_profile_dir(args.template)
        if src is None:
            raise SystemExit(f"template profile '{args.template}' not found")
        dst = USER_PROFILES / args.new_profile
        if dst.exists():
            raise SystemExit(f"{dst} already exists")
        shutil.copytree(src, dst)
        toml = dst / "profile.toml"
        toml.write_text(toml.read_text().replace(f'database = "dixie_{args.template}"',
                                                 f'database = "dixie_{args.new_profile}"'))
        print(f"created {dst} from '{args.template}'. Edit profile.toml, then: dixie --profile {args.new_profile}")
        return

    os.environ.setdefault("TEXTUAL_COLOR_SYSTEM", choose_colors(args.colors))
    if args.colors:
        os.environ["TEXTUAL_COLOR_SYSTEM"] = choose_colors(args.colors)
    from .app import DixieApp

    DixieApp.for_profile(load_profile(args.profile)).run()


if __name__ == "__main__":
    main()
