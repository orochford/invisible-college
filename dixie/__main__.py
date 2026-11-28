"""`python -m dixie <command>`: run one of the headless commands (dixie/cli.py) here, in the foreground.

The web UI is the Go server (`dixie serve`); from it, these commands run as queued jobs (`dixie job …`, run by
`python -m dixie.jobs_runner`). The worker is `python -m dixie.worker_api`.
"""
from __future__ import annotations


def main() -> None:
    import sys
    from .cli import COMMANDS
    argv = sys.argv[1:]
    words = [w for i, w in enumerate(argv) if not w.startswith("-") and (i == 0 or argv[i - 1] not in ("-p", "--profile"))]
    if not words or words[0] not in COMMANDS:
        print("usage: python -m dixie [--profile NAME] COMMAND [ARGS...]\n\ncommands: " + ", ".join(COMMANDS) +
              "\n\nThe web UI is the Go server: dixie serve.", file=sys.stderr)
        raise SystemExit(2)
    from .cli import main as cli_main
    raise SystemExit(cli_main(argv))


if __name__ == "__main__":
    main()
