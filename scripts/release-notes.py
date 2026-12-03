"""Print the current changelog entry. An optional Git tag must match VERSION."""

from datetime import date
from pathlib import Path
import re
import sys

version = Path("VERSION").read_text().strip()
upstream = Path("UPSTREAM_VERSION").read_text().strip()
for value in (version, upstream):
    if not re.fullmatch(r"(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}", value):
        sys.exit(f"Expected a stable three-part version, got {value!r}")
if version.rsplit(".", 1)[0] != upstream.rsplit(".", 1)[0]:
    sys.exit("VERSION and UPSTREAM_VERSION must target the same major.minor")
if sys.argv[1:] and sys.argv[1:] != [f"v{version}"]:
    sys.exit(f"Expected tag v{version}")

sections = re.split(r"^## (.+)$", Path("CHANGELOG.md").read_text(), flags=re.MULTILINE)
headers = sections[1::2]
prefix = f"{version} - "
if not headers or not headers[0].startswith(prefix) or sum(h.startswith(prefix) for h in headers) != 1:
    sys.exit(f"Expected one entry for {version} at the top of CHANGELOG.md")
date.fromisoformat(headers[0].removeprefix(prefix))
notes = sections[2].strip()
if not notes:
    sys.exit("Release notes are empty")
print(notes)
