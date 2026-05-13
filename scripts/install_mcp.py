"""Idempotent MCP config wiring for Claude Desktop.

Usage:
    uv --directory whatsapp-mcp-server run python scripts/install_mcp.py \
        --repo-root /abs/path/to/whatsapp-mcp \
        --client claude

What it does:
    Locates the Claude Desktop config file for the current platform, merges
    a `whatsapp` server entry into `mcpServers`, and writes the file back.
    Preserves any other servers the user already has. Backs up the existing
    config to `<config>.bak` before writing.
"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import sys
from pathlib import Path


def claude_config_path() -> Path:
    """Return the platform-specific path to claude_desktop_config.json."""
    if sys.platform == "darwin":
        return Path.home() / "Library" / "Application Support" / "Claude" / "claude_desktop_config.json"
    if sys.platform == "win32":
        appdata = os.environ.get("APPDATA") or str(Path.home() / "AppData" / "Roaming")
        return Path(appdata) / "Claude" / "claude_desktop_config.json"
    # Linux / others: Claude Desktop is not officially supported; pick a
    # reasonable XDG-style path so the file lands somewhere the user can
    # symlink later if needed.
    xdg = os.environ.get("XDG_CONFIG_HOME") or str(Path.home() / ".config")
    return Path(xdg) / "Claude" / "claude_desktop_config.json"


def find_uv() -> str:
    """Return an absolute path to `uv`, or just 'uv' if not findable."""
    uv = shutil.which("uv")
    return uv or "uv"


def build_entry(repo_root: Path) -> dict:
    server_dir = repo_root / "whatsapp-mcp-server"
    if not server_dir.exists():
        raise SystemExit(f"whatsapp-mcp-server directory not found at {server_dir}")
    return {
        "command": find_uv(),
        "args": [
            "--directory",
            str(server_dir.resolve()),
            "run",
            "main.py",
        ],
    }


def merge_into(config: dict, entry: dict, server_name: str = "whatsapp") -> bool:
    """Insert/replace the `whatsapp` server. Return True if config changed."""
    servers = config.setdefault("mcpServers", {})
    if servers.get(server_name) == entry:
        return False
    servers[server_name] = entry
    return True


def write_config(path: Path, config: dict) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    if path.exists():
        backup = path.with_suffix(path.suffix + ".bak")
        shutil.copy2(path, backup)
        print(f"Backed up existing config to {backup}")
    path.write_text(json.dumps(config, indent=2) + "\n", encoding="utf-8")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo-root", required=True, type=Path,
                        help="Absolute path to the whatsapp-mcp repo root")
    parser.add_argument("--client", default="claude", choices=["claude"],
                        help="Which client to wire (only claude supported for now)")
    parser.add_argument("--server-name", default="whatsapp",
                        help="Key under mcpServers to use (default: whatsapp)")
    parser.add_argument("--dry-run", action="store_true",
                        help="Print the merged config instead of writing it")
    args = parser.parse_args(argv)

    repo_root = args.repo_root.resolve()
    entry = build_entry(repo_root)

    if args.client == "claude":
        path = claude_config_path()
    else:
        raise SystemExit(f"Unsupported client: {args.client}")

    if path.exists():
        try:
            config = json.loads(path.read_text(encoding="utf-8"))
            if not isinstance(config, dict):
                raise ValueError("config root must be a JSON object")
        except (json.JSONDecodeError, ValueError) as e:
            print(f"Existing config at {path} is not valid JSON: {e}", file=sys.stderr)
            print("Refusing to overwrite — fix the file or remove it and re-run.", file=sys.stderr)
            return 2
    else:
        config = {}

    changed = merge_into(config, entry, server_name=args.server_name)

    if args.dry_run:
        print(json.dumps(config, indent=2))
        return 0

    if not changed:
        print(f"{path}: already configured — no changes.")
        return 0

    write_config(path, config)
    print(f"Wrote {path}")
    print("Restart Claude Desktop to pick up the new server.")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
