"""Give every checked-out file an mtime derived from its content.

go test keys a cached test result on the mtime and size of each file the test
opens, and a fresh checkout stamps every file with the current time, so
packages that read testdata never hit a restored cache. Here each tracked file
gets a fixed time computed from its git blob hash, down to the nanosecond,
which go test hashes too: the same content gets the same mtime in every
checkout, and changed content of the same size collides with odds near 2^-59,
so a restored result is reused only for the same bytes. Directories get one fixed
time; go hashes a directory by its entries' names, sizes and mtimes.
"""

import os
import subprocess
import sys

BASE = 946684800  # 2000-01-01T00:00:00Z
SPAN = 1 << 29  # ~17 years, well past go test's "too new to cache" cutoff
NS = 1_000_000_000


def tracked(repo):
    out = subprocess.run(
        ["git", "-C", repo, "ls-files", "-s", "-z"],
        check=True,
        capture_output=True,
    ).stdout
    for entry in out.split(b"\0"):
        if not entry:
            continue
        meta, path = entry.split(b"\t", 1)
        mode, blob, _stage = meta.split(b" ")
        yield mode, blob.decode(), os.path.join(repo, path.decode())


def pin_files(repo):
    count = 0
    for mode, blob, path in tracked(repo):
        if mode == b"160000":  # submodule: pin its own tree if checked out
            if os.path.exists(os.path.join(path, ".git")):
                count += pin_files(path)
            continue
        if not os.path.lexists(path):
            continue
        t = (BASE + int(blob[:8], 16) % SPAN) * NS + int(blob[8:16], 16) % NS
        os.utime(path, ns=(t, t), follow_symlinks=False)
        count += 1
    return count


def pin_dirs(root):
    for dirpath, dirnames, _ in os.walk(root):
        dirnames[:] = [d for d in dirnames if d != ".git"]
        os.utime(dirpath, (BASE, BASE))


def main():
    root = sys.argv[1] if len(sys.argv) > 1 else "."
    files = pin_files(root)
    pin_dirs(root)
    print(f"pinned mtimes of {files} files")


if __name__ == "__main__":
    main()
