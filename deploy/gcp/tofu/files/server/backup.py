"""Copy a SQLite file that another process writes, check the copy, and write it compressed."""

import gzip
import shutil
import sqlite3
import sys

source, target = sys.argv[1:]

live = sqlite3.connect(f"file:{source}?mode=ro", uri=True, timeout=30)
copy = sqlite3.connect(target)
live.backup(copy)
live.close()

# The copy of a file in WAL mode is in WAL mode too, and would need its side files.
copy.execute("PRAGMA journal_mode=DELETE")
result = copy.execute("PRAGMA integrity_check").fetchall()
versions = copy.execute("SELECT count(*) FROM schema_migrations").fetchone()[0]
copy.close()
if result != [("ok",)] or versions == 0:
    sys.exit(f"the copy is damaged: {result}, {versions} schema versions")

with open(target, "rb") as plain, gzip.open(target + ".gz", "wb") as packed:
    shutil.copyfileobj(plain, packed)
