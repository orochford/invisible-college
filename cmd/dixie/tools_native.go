package main

// The Go tools (agent.AddNative in each package's init); internal/web installs them over the bridged ones.
import (
	_ "dixie/internal/tools/chronicle"
	_ "dixie/internal/tools/creatures"
	_ "dixie/internal/tools/dossiers"
	_ "dixie/internal/tools/library"
	_ "dixie/internal/tools/sources"
	_ "dixie/internal/tools/texts"
	_ "dixie/internal/tools/webtools"
)
