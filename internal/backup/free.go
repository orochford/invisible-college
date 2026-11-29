package backup

import "dixie/internal/localmodels"

func freeBytes(dir string) (int64, error) { return localmodels.FreeBytes(dir) }
