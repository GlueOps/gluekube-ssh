package autoglue

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Resolved is a cluster found by name, with the org it is in.
type Resolved struct {
	Org     Org
	Cluster Cluster
}

// NotFoundError says which org or cluster was not found, and what exists instead.
type NotFoundError struct {
	Kind      string   // "org" or "cluster"
	Name      string   // what was asked for
	Available []string // sorted, unique names (clusters seen, or orgs)
	// ListErrors are the orgs whose cluster list could not be read: the cluster may be in one.
	ListErrors []error
}

func (e *NotFoundError) Error() string {
	s := fmt.Sprintf("%s %q not found", e.Kind, e.Name)
	if len(e.Available) > 0 {
		s += "; available: " + strings.Join(e.Available, ", ")
	}
	if len(e.ListErrors) > 0 {
		s += "; " + fmt.Sprint(len(e.ListErrors)) + " org(s) could not be listed: " + errors.Join(e.ListErrors...).Error()
	}
	return s
}

func (e *NotFoundError) Unwrap() []error { return e.ListErrors }

// Resolve finds the cluster called name (its FQDN) the way the bash resolve_cluster did.
//
// With orgFilter only the org of that name is searched. Without it every org is searched,
// starting with the org the name points to: the cluster name minus its first DNS label
// ("nonprod.foobar.onglueops.com" lives in "foobar.onglueops.com"), so the usual case is one
// /clusters call; the other orgs are tried in the API's order if the convention does not hold.
// The first exact match wins.
//
// An org whose clusters cannot be listed does not stop the search (as in bash), but if the
// cluster is not found the error says which orgs failed instead of pretending it is not there.
func Resolve(ctx context.Context, c *Client, name, orgFilter string) (*Resolved, error) {
	orgs, err := c.Orgs(ctx)
	if err != nil {
		return nil, err
	}
	if len(orgs) == 0 {
		return nil, errors.New("no organizations found (check the profile's API key and endpoint)")
	}
	if orgFilter != "" {
		if orgs, err = SelectOrgs(orgs, orgFilter); err != nil {
			return nil, err
		}
	} else if _, guess, ok := strings.Cut(name, "."); ok && guess != "" {
		orgs = guessFirst(orgs, guess)
	}

	var seen []string
	var listErrs []error
	for _, o := range orgs {
		clusters, err := c.Clusters(ctx, o.ID)
		if err != nil {
			listErrs = append(listErrs, fmt.Errorf("org %q: %w", o.Name, err))
			continue
		}
		for _, cl := range clusters {
			seen = append(seen, cl.Name)
		}
		for _, cl := range clusters {
			if cl.Name == name {
				full, err := c.Cluster(ctx, o.ID, cl.ID)
				if err != nil {
					return nil, err
				}
				return &Resolved{Org: o, Cluster: full}, nil
			}
		}
	}
	return nil, &NotFoundError{Kind: "cluster", Name: name, Available: sortedUnique(seen), ListErrors: listErrs}
}

// SelectOrgs narrows orgs to the one called name (the --org flag). No such org is a
// NotFoundError that lists the orgs there are.
func SelectOrgs(orgs []Org, name string) ([]Org, error) {
	var only []Org
	names := make([]string, 0, len(orgs))
	for _, o := range orgs {
		names = append(names, o.Name)
		if o.Name == name {
			only = append(only, o)
		}
	}
	if len(only) == 0 {
		return nil, &NotFoundError{Kind: "org", Name: name, Available: sortedUnique(names)}
	}
	return only, nil
}

// guessFirst moves the orgs called guess to the front, keeping the order of the rest.
func guessFirst(orgs []Org, guess string) []Org {
	out := make([]Org, 0, len(orgs))
	for _, o := range orgs {
		if o.Name == guess {
			out = append(out, o)
		}
	}
	for _, o := range orgs {
		if o.Name != guess {
			out = append(out, o)
		}
	}
	return out
}

func sortedUnique(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}
