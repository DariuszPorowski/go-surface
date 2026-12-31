package diff

import (
	"go/types"

	"github.com/dariuszporowski/go-surface/internal/compat"
	"golang.org/x/tools/go/packages"
)

// PublicExposure returns what the exported API of roots exposes.
func PublicExposure(roots map[string]*packages.Package) compat.Exposure {
	return publicExposure(roots, nil)
}

func publicExposure(roots map[string]*packages.Package, include func(types.Object) bool) compat.Exposure {
	typed := make([]*types.Package, 0, len(roots))
	for _, pkg := range roots {
		typed = append(typed, pkg.Types)
	}
	return compat.Expose(typed, include)
}
