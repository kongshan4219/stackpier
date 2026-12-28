"""Self-contained synthetic project templates for the real M6 acceptance runner."""

from pathlib import Path

COMPOSE = """services:
  heartbeat:
    image: busybox:1.37.0
    volumes:
      - ./smoke-data:/smoke-data:ro
    command: ["/bin/sh", "-ec", "while true; do cat /smoke-data/message.txt; sleep 2; done"]
"""


def create_sample(dest: Path, kind: str):
    """Never read user projects; all input is controlled by this run."""
    dest.mkdir(parents=True)
    (dest / "smoke-data").mkdir()
    (dest / "smoke-data/message.txt").write_bytes(b"smoke-v1\n")
    if kind in ("binary", "systemd-service", "systemd-timer"):
        name = {"binary": "heartbeat.sh", "systemd-service": "start.sh", "systemd-timer": "run.sh"}[kind]
        body = "cat smoke-data/message.txt\n" if kind == "systemd-timer" else "while true; do cat smoke-data/message.txt; sleep 2; done\n"
        script = dest / name
        script.write_bytes(("#!/bin/sh\nset -eu\n" + body).encode())
        script.chmod(0o755)
    elif kind == "docker-compose":
        (dest / "compose.yaml").write_bytes(COMPOSE.encode())
    elif kind == "dockerfile":
        (dest / "Dockerfile").write_bytes(b'FROM busybox:1.37.0\nWORKDIR /app\nCOPY smoke-data /app/smoke-data\nCMD ["sh", "-ec", "while true; do cat smoke-data/message.txt; sleep 2; done"]\n')
        (dest / "compose.yaml").write_bytes(b"services:\n  built:\n    build: .\n")
    else:
        raise ValueError(f"Unknown synthetic sample: {kind}")
