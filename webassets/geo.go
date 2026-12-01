package webassets

import "embed"

// Geo holds the base maps every map page draws on, shipped with the app so no map needs the network (sources and
// licences in packaging/NOTICE.txt): Natural Earth country outlines at 1:110m and 1:50m (as world-atlas TopoJSON),
// admin-1 (state and province) boundary lines from 1:10m simplified to about 2 km (delta-encoded, 0.01° units),
// lakes and rivers at 1:50m (TopoJSON) and populated places at 1:50m (name, lon, lat, scale rank, capital).
//
//go:embed geo/*.json
var Geo embed.FS
