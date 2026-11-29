"""Convert a saved report-family model (dixie/families.py's joblib) to the Go model file.

    .venv/bin/python scripts/families_model_to_go.py ~/.cache/dixie/families/dixie-run2.joblib \
        ~/dixie-workspace/models/families-dixie-run2.json.gz

The Go file (internal/clijobs/stats_families.go, FamLoadModel) holds the same things: the word and field
vectorisers (vocabulary, idf), the SVD components, the family centres, every clustered report's vector, label and
verdict, and the family ids. The Go reader's neighbours (DIXIE_FAMILIES_GO=1) and `families --assign` in Go read it,
so a run built by Python can be served without a refit. Reads no database and writes only OUT.
"""
import base64
import gzip
import json
import os
import sys
import time


def matrix(a, dtype):
    import numpy as np
    a = np.ascontiguousarray(a, dtype=dtype)
    return {"rows": int(a.shape[0]), "cols": int(a.shape[1]),
            "data": base64.b64encode(a.astype(a.dtype.newbyteorder("<")).tobytes()).decode()}


def vstate(v, tfidf: bool) -> dict:
    vocab = sorted(v.vocabulary_, key=v.vocabulary_.get)
    s = {"token_pattern": v.token_pattern, "ngram_max": v.ngram_range[1],
         "min_df": v.min_df if isinstance(v.min_df, int) else 1, "max_df": float(v.max_df),
         "max_features": v.max_features or 0, "binary": bool(v.binary), "tfidf": tfidf, "vocabulary": vocab}
    if tfidf:
        s["idf"] = [float(x) for x in v.idf_]
    return s


def convert(src: str, dst: str, field_weight: float = 0.3) -> None:
    import joblib
    import numpy as np
    m = joblib.load(src)
    base = os.path.basename(src)
    db, run = base[:-len(".joblib")].rsplit("-run", 1)
    out = {"format": "dixie-families-go/1", "db": db, "run_id": int(run),
           "created_at": time.strftime("%Y-%m-%dT%H:%M:%S"), "source": "converted from " + base,
           "words": vstate(m["vec"], True), "fields": vstate(m["fvec"], False) if m["has_fields"] else None,
           "field_weight": field_weight, "dim": int(m["dim"]),
           "components": matrix(m["svd"].components_, np.float64), "centres": matrix(m["C"], np.float32),
           "family_ids": [int(x) for x in m["family_ids"]], "ids": [int(x) for x in m["ids"]],
           "labels": [int(x) for x in m["labels"]], "explained": [bool(x) for x in m["explained"]],
           "vectors": matrix(m["Z"], np.float32)}
    os.makedirs(os.path.dirname(os.path.abspath(dst)), exist_ok=True)
    tmp = dst + ".tmp"
    with gzip.open(tmp, "wt") as f:
        json.dump(out, f)
    os.replace(tmp, dst)


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(__doc__)
    convert(sys.argv[1], sys.argv[2])
    print("wrote", sys.argv[2])
