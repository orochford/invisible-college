// How webassets/geo/lakes.json, rivers.json and places.json were made (admin1.json: build_lines.py).
// npm i topojson-server@3.0.1 topojson-simplify@3.0.3 topojson-client@3.1.0; node build_topo.js <natural-earth geojson dir> <out dir>
// Inputs: ne_50m_lakes, ne_50m_rivers_lake_centerlines, ne_50m_populated_places_simple (github.com/nvkelso/natural-earth-vector, geojson/).
// world-110m.json and world-50m.json are world-atlas@2.0.2 countries-110m.json and countries-50m.json unchanged.
// Natural Earth GeoJSON -> small quantized TopoJSON.
const fs = require("fs"), path = require("path");
const {topology} = require("topojson-server"), {presimplify, simplify, quantile, filter: filterAttached, filterWeight} = require("topojson-simplify");
const {quantize} = require("topojson-client");
const [dl, out] = process.argv.slice(2);
const rd = f => JSON.parse(fs.readFileSync(path.join(dl, f), "utf8"));
const r = (x, n) => Math.round(x * 10 ** n) / 10 ** n;
function topo(name, fc, keep, q, props) {
  fc.features.forEach(f => { f.properties = props ? props(f.properties) : {}; });
  let t = topology({[name]: fc});
  t = presimplify(t);
  t = simplify(t, quantile(t, 1 - keep));
  t = filterAttached(t, filterWeight(t, quantile(t, 1 - keep)));
  t = quantize(t, q);
  t.objects[name].geometries.forEach(g => delete g.bbox); delete t.bbox;
  return t;
}
const lakes = rd("ne_50m_lakes.geojson");
lakes.features = lakes.features.filter(f => f.properties.scalerank <= 4);
fs.writeFileSync(path.join(out, "lakes.json"), JSON.stringify(topo("lakes", lakes, 0.4, 3e4)));
const rivers = rd("ne_50m_rivers_lake_centerlines.geojson");
rivers.features = rivers.features.filter(f => f.properties.scalerank <= 5);
fs.writeFileSync(path.join(out, "rivers.json"), JSON.stringify(topo("rivers", rivers, 0.35, 3e4)));
// cities: [name, lon, lat, rank] rank 0 (biggest) .. 10
const pp = rd("ne_50m_populated_places_simple.geojson").features.map(f => f.properties)
  .sort((a, b) => a.scalerank - b.scalerank || b.pop_max - a.pop_max)
  .map(p => [p.nameascii || p.name, r(p.longitude, 2), r(p.latitude, 2), p.scalerank, p.adm0cap ? 1 : 0]);
fs.writeFileSync(path.join(out, "places.json"), JSON.stringify({cols: ["name", "lon", "lat", "rank", "capital"], rows: pp}));
