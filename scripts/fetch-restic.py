#!/usr/bin/env python3
"""Download pinned restic fixtures; verify compressed artifact before installing."""
import argparse
import bz2
import hashlib
from pathlib import Path
import urllib.request

VERSION = "0.19.1"
SHA256 = {
    "darwin_arm64": "7be0a144ccc377880f294204aa271d76e4b79554b42a751151d425ce6ebac143",
    "linux_arm64": "a5f64aaab53d51e311fa3829124c5b703f2d14cf187d8640b6be3b2b49376465",
    "linux_amd64": "f415415624dcc452f2a02b8c33641791a8c6d6d3b65bbb3543fcf9a25151585c",
}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("platform", choices=SHA256, nargs="+")
    args = parser.parse_args()
    destination = Path(__file__).resolve().parent.parent / "bin" / "tools"
    destination.mkdir(parents=True, exist_ok=True)
    for platform in args.platform:
        filename = f"restic_{VERSION}_{platform}.bz2"
        with urllib.request.urlopen(f"https://github.com/restic/restic/releases/download/v{VERSION}/{filename}", timeout=60) as response:
            compressed = response.read(64 << 20)
        if hashlib.sha256(compressed).hexdigest() != SHA256[platform]:
            raise SystemExit("restic artifact checksum mismatch")
        temporary = destination / ("restic-" + platform + ".partial")
        temporary.write_bytes(bz2.decompress(compressed))
        temporary.chmod(0o755)
        temporary.replace(destination / ("restic-" + platform))
        print(f"verified restic {VERSION} {platform}")


if __name__ == "__main__":
    main()
