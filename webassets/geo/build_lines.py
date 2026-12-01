# How webassets/geo/admin1.json was made: python3 build_lines.py ne_10m_admin_1_states_provinces_lines.geojson admin1.json 0.03 0.05
# python3 -I lines.py in.geojson out.json tol minlen: lines -> {"scale":100,"lines":[[x0,y0,dx1,dy1,...],...]} (delta ints, 0.01 deg)
import json, sys
src, dst, tol, minext = sys.argv[1], sys.argv[2], float(sys.argv[3]), float(sys.argv[4])
def dp(pts, tol):
    if len(pts) < 3: return pts
    keep = [0, len(pts) - 1]; stack = [(0, len(pts) - 1)]; mark = [False] * len(pts); mark[0] = mark[-1] = True
    while stack:
        a, b = stack.pop(); ax, ay = pts[a]; bx, by = pts[b]; dx, dy = bx - ax, by - ay; L = (dx*dx + dy*dy) ** .5 or 1e-12
        best, bi = -1, -1
        for i in range(a + 1, b):
            px, py = pts[i]; d = abs(dy*px - dx*py + bx*ay - by*ax) / L if (dx or dy) else ((px-ax)**2+(py-ay)**2)**.5
            if d > best: best, bi = d, i
        if best > tol: mark[bi] = True; stack += [(a, bi), (bi, b)]
    return [p for p, m in zip(pts, mark) if m]
fc = json.load(open(src)); out = []; npts = 0
for f in fc["features"]:
    g = f.get("geometry")
    if not g: continue
    parts = [g["coordinates"]] if g["type"] == "LineString" else g["coordinates"]
    for line in parts:
        xs = [p[0] for p in line]; ys = [p[1] for p in line]
        if max(max(xs) - min(xs), max(ys) - min(ys)) < minext: continue
        s = dp([(p[0], p[1]) for p in line], tol)
        q = []; px = py = 0
        for x, y in s:
            ix, iy = round(x * 100), round(y * 100)
            if q and ix == px and iy == py: continue
            q += [ix - px, iy - py] if q else [ix, iy]; px, py = ix, iy
        if len(q) >= 4: out.append(q); npts += len(q) // 2
json.dump({"scale": 100, "lines": out}, open(dst, "w"), separators=(",", ":"))
print(len(out), npts)
