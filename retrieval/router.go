package retrieval

import (
	"slices"
	"sort"

	"github.com/shadwayhq/shadway-runtime/artifact"
	"github.com/shadwayhq/shadway-runtime/epistemic"
	"github.com/shadwayhq/shadway-runtime/source"
)

// Need is the routing view of an information need: what subject areas it
// concerns, which source classes could settle it, and what kind of object
// would answer it. The router reads nothing else about the need.
type Need struct {
	ID              string
	Domains         []source.InformationDomain
	RequiredClasses []epistemic.SourceClass
	ObjectKinds     []artifact.Kind
}

// Route is the ordered set of instances that can serve one need. The
// research planner chooses among these and never outside them.
type Route struct {
	NeedID            string
	SourceInstanceIDs []string
}

// Plan maps every need to the granted instances that can serve it. It is
// deterministic: instances are ordered by id, and the same needs and catalog
// always produce the same routes.
//
// An instance serves a need when it is active, it is searchable or
// queryable, its domains intersect the need's domains (a need with no
// domains matches every domain), its object kinds intersect the need's (same
// rule), and it can yield at least one of the need's required classes. The
// class rule only excludes: a descriptor that lists no possible classes is
// treated as able to yield any class, because the object is classified on
// its own content after the fetch.
func Plan(needs []Need, catalog []source.Instance) []Route {
	ordered := make([]source.Instance, 0, len(catalog))
	for _, inst := range catalog {
		if inst.Status != source.StatusActive {
			continue
		}
		if !inst.Descriptor.Modes.Search && !inst.Descriptor.Modes.Query {
			continue
		}
		ordered = append(ordered, inst)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].ID < ordered[j].ID })

	routes := make([]Route, 0, len(needs))
	for _, need := range needs {
		r := Route{NeedID: need.ID}
		for _, inst := range ordered {
			if serves(inst.Descriptor, need) {
				r.SourceInstanceIDs = append(r.SourceInstanceIDs, inst.ID)
			}
		}
		routes = append(routes, r)
	}
	return routes
}

func serves(d source.Descriptor, need Need) bool {
	if len(need.Domains) > 0 && !intersects(d.Domains, need.Domains) {
		return false
	}
	if len(need.ObjectKinds) > 0 && !intersects(d.ObjectKinds, need.ObjectKinds) {
		return false
	}
	if len(need.RequiredClasses) > 0 && len(d.PossibleSourceClasses) > 0 &&
		!intersects(d.PossibleSourceClasses, need.RequiredClasses) {
		return false
	}
	return true
}

func intersects[T comparable](a, b []T) bool {
	for _, x := range a {
		if slices.Contains(b, x) {
			return true
		}
	}
	return false
}
