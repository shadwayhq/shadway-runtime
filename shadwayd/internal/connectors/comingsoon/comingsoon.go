// Package comingsoon lists the apps shown in the catalog as "Coming soon":
// identity, logo domain, a description, the objects planned, and design
// notes for whoever builds each one. These manifests carry no adapter and no
// executable code. A workspace can request one (recording its intended use),
// and the builder chat names the app plainly and offers what works today (a
// "Use a website" node, the generic HTTP call, or a file hand-off) rather
// than building a broken node.
//
// Building one follows docs/CONNECTORS.md: move its manifest into its own
// package with an adapter, add recorded fixtures, pass connectortest, add a
// starter template, and flip its status to available.
//
// Microsoft Teams is deliberately absent until its chat interactions are
// designed.
package comingsoon

import (
	"github.com/shadwayhq/shadway-runtime/shadwayd/internal/connectors"
)

// All returns every coming-soon listing.
func All() []connectors.Manifest {
	return []connectors.Manifest{
		slack(), notion(), docusign(), salesforce(), hubspot(), linear(), jira(),
		quickbooks(), stripe(), autodeskConstructionCloud(), procore(), trimble(), sage300CRE(),
	}
}

func object(name, label, description string) connectors.Object {
	return connectors.Object{Name: name, Label: label, Description: description}
}

func listing(id, name, domain, description string, auth connectors.AuthKind, scopes []connectors.ScopeLevel, objects []connectors.Object, notes string) connectors.Manifest {
	return connectors.Manifest{
		ID: id, Name: name, Domain: domain, Description: description, Status: connectors.StatusComingSoon,
		Auth: connectors.Auth{Kind: auth}, Scopes: scopes, Objects: objects, Notes: notes,
	}
}
