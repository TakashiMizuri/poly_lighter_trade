#!/usr/bin/env python3
"""Download a prod diagnostic tar and unpack it into diagnostics/<window range>/.

The archive on the VPS is always /tmp/poly-lighter-diagnostic.tar.gz, so a
second scp would otherwise replace the previous snapshot. This script keeps
each download under its own folder, named from the first and last 5m window
in the sqlite backup. An existing folder is left untouched.
"""
from __future__ import annotations

import argparse
import re
import shutil
import sqlite3
import subprocess
import sys
import tarfile
import tempfile
from datetime import datetime, timezone
from pathlib import Path

REPO = Path(__file__).resolve().parents[1]
DEFAULT_REMOTE = "/tmp/poly-lighter-diagnostic.tar.gz"
DATE_RE = re.compile(
    r"([A-Z][a-z]{2})\s+([A-Z][a-z]{2})\s+(\d+)\s+(\d{2}):(\d{2}):(\d{2})\s+UTC\s+(\d{4})"
)


def folder_name(start: int, end: int) -> str:
    """UTC window bounds, safe on Windows (no colons)."""

    def stamp(ts: int) -> str:
        return datetime.fromtimestamp(ts, timezone.utc).strftime("%Y-%m-%dT%H%MZ")

    return f"{stamp(start)}--{stamp(end)}"


def window_bounds(db_path: Path) -> tuple[int, int] | None:
    # immutable: read the snapshot without creating -wal/-shm next to it.
    uri = f"{db_path.resolve().as_uri()}?mode=ro&immutable=1"
    con = sqlite3.connect(uri, uri=True)
    try:
        row = con.execute("select min(window_ts), max(window_ts) from windows").fetchone()
    except sqlite3.Error:
        return None
    finally:
        con.close()
    if row is None or row[0] is None or row[1] is None:
        return None
    return int(row[0]), int(row[1])


def fetched_name(payload: Path) -> str:
    date_file = payload / "date.txt"
    if date_file.is_file():
        match = DATE_RE.search(date_file.read_text(encoding="utf-8", errors="replace"))
        if match:
            text = f"{match.group(1)} {match.group(2)} {int(match.group(3)):02d} {match.group(4)}:{match.group(5)}:{match.group(6)} UTC {match.group(7)}"
            when = datetime.strptime(text, "%a %b %d %H:%M:%S UTC %Y").replace(tzinfo=timezone.utc)
            return "fetched-" + when.strftime("%Y-%m-%dT%H%MZ")
    return "fetched-" + datetime.now(timezone.utc).strftime("%Y-%m-%dT%H%MZ")


def find_payload(extracted: Path) -> Path:
    entries = [p for p in extracted.iterdir() if p.name not in {".", ".."}]
    if len(entries) == 1 and entries[0].is_dir():
        return entries[0]
    return extracted


def find_database(payload: Path) -> Path | None:
    snaps = sorted(payload.rglob("bot-snap.db"))
    if snaps:
        return snaps[0]
    dbs = sorted(p for p in payload.rglob("*.db") if p.is_file())
    return dbs[0] if dbs else None


def snapshot_dir_name(payload: Path) -> str:
    db_path = find_database(payload)
    if db_path is not None:
        bounds = window_bounds(db_path)
        if bounds is not None:
            return folder_name(*bounds)
    return fetched_name(payload)


def safe_extract(archive: Path, dest: Path) -> None:
    dest = dest.resolve()
    with tarfile.open(archive, "r:*") as tar:
        for member in tar.getmembers():
            target = (dest / member.name).resolve()
            if target != dest and dest not in target.parents:
                raise SystemExit(f"в архиве путь наружу, не распаковываю: {member.name}")
        tar.extractall(dest, filter="data")


def unpack(archive: Path, dest_root: Path) -> Path:
    dest_root.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="poly-diag-") as tmp:
        extracted = Path(tmp) / "extract"
        extracted.mkdir()
        safe_extract(archive, extracted)
        payload = find_payload(extracted)
        name = snapshot_dir_name(payload)
        dest = dest_root / name
        if dest.exists():
            raise SystemExit(f"уже есть {dest} — не перезаписываю")
        # Move the payload out before the temp dir is deleted.
        dest.parent.mkdir(parents=True, exist_ok=True)
        shutil.move(str(payload), str(dest))
    return dest


def download(host: str, remote: str, dest: Path) -> None:
    subprocess.run(["scp", f"{host}:{remote}", str(dest)], check=True)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Забрать диагностический архив прода и разложить по диапазону окон")
    parser.add_argument("--host", help="куда scp, например root@45.134.218.19")
    parser.add_argument("--remote", default=DEFAULT_REMOTE, help="путь tar.gz на VPS")
    parser.add_argument("--archive", type=Path, help="уже скачанный tar.gz, без scp")
    parser.add_argument("--dest", type=Path, default=REPO / "diagnostics", help="куда складывать снимки")
    parser.add_argument("--self-test", action="store_true")
    args = parser.parse_args(argv)
    if args.self_test:
        self_test()
        return 0
    if args.archive is None and not args.host:
        parser.error("нужен --host или --archive")

    if args.archive is not None:
        archive = args.archive
        if not archive.is_file():
            print(f"нет файла {archive}", file=sys.stderr)
            return 1
        dest = unpack(archive, args.dest)
    else:
        with tempfile.TemporaryDirectory(prefix="poly-diag-tar-") as tmp:
            archive = Path(tmp) / "poly-lighter-diagnostic.tar.gz"
            download(args.host, args.remote, archive)
            dest = unpack(archive, args.dest)
    print(dest)
    return 0


def _tar_of(root: Path, archive: Path) -> None:
    with tarfile.open(archive, "w:gz") as tar:
        tar.add(root, arcname=root.name)


def _make_snapshot(root: Path, start: int, end: int, when: str | None = None) -> None:
    data = root / "data"
    data.mkdir(parents=True)
    con = sqlite3.connect(data / "bot-snap.db")
    con.execute("create table windows (window_ts integer)")
    if start:
        con.execute("insert into windows values (?)", (start,))
        con.execute("insert into windows values (?)", (end,))
    con.commit()
    con.close()
    if when:
        (root / "date.txt").write_text(when + "\n", encoding="utf-8")


def self_test() -> None:
    start = int(datetime(2026, 11, 24, 17, 15, tzinfo=timezone.utc).timestamp())
    end = int(datetime(2026, 11, 28, 2, 5, tzinfo=timezone.utc).timestamp())
    expected = folder_name(start, end)
    assert expected == "2026-11-24T1715Z--2026-11-28T0205Z"

    with tempfile.TemporaryDirectory() as tmp:
        tmp_path = Path(tmp)
        snap = tmp_path / "poly-lighter-diagnostic"
        _make_snapshot(snap, start, end)
        archive = tmp_path / "a.tar.gz"
        _tar_of(snap, archive)
        dest_root = tmp_path / "diagnostics"
        got = unpack(archive, dest_root)
        assert got.name == expected
        assert (got / "data" / "bot-snap.db").is_file()
        assert window_bounds(got / "data" / "bot-snap.db") == (start, end)
        try:
            unpack(archive, dest_root)
        except SystemExit as exc:
            assert "не перезаписываю" in str(exc)
        else:
            raise AssertionError("second unpack overwrote the snapshot")
        assert got.is_dir()

        later = int(datetime(2026, 12, 1, 0, 0, tzinfo=timezone.utc).timestamp())
        snap2 = tmp_path / "poly-lighter-diagnostic-2"
        _make_snapshot(snap2, start, later)
        archive2 = tmp_path / "b.tar.gz"
        _tar_of(snap2, archive2)
        got2 = unpack(archive2, dest_root)
        assert got2 != got and got.is_dir() and got2.is_dir()

        empty = tmp_path / "empty-snap"
        _make_snapshot(empty, 0, 0, "Fri Dec  4 14:58:18 UTC 2026")
        # start 0 still inserts nothing because `if start`
        archive3 = tmp_path / "c.tar.gz"
        _tar_of(empty, archive3)
        got3 = unpack(archive3, dest_root)
        assert got3.name == "fetched-2026-12-04T1458Z"

        evil = tmp_path / "evil.tar.gz"
        source = tmp_path / "src"
        source.mkdir()
        payload = source / "evil.txt"
        payload.write_text("nope", encoding="utf-8")
        with tarfile.open(evil, "w:gz") as tar:
            info = tar.gettarinfo(payload, arcname="../evil.txt")
            with payload.open("rb") as raw:
                tar.addfile(info, raw)
        try:
            unpack(evil, dest_root)
        except (SystemExit, tarfile.TarError):
            pass
        else:
            raise AssertionError("traversal archive was extracted")
        assert not (tmp_path / "evil.txt").exists()
        assert not (dest_root / "evil.txt").exists()
    print("self-test ok")


if __name__ == "__main__":
    raise SystemExit(main())
