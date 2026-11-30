"""zipdir.py DIR OUT.zip: zip the contents of DIR (paths relative to DIR, unix modes kept) for publish-build-deps.sh."""
import os
import sys
import zipfile

src, out = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED, compresslevel=6) as z:
    for root, dirs, files in os.walk(src):
        dirs.sort()
        for f in sorted(files):
            p = os.path.join(root, f)
            z.write(p, os.path.relpath(p, src))  # ZipInfo.from_file keeps st_mode (executable bits)
