// Package repo is what gluekube-ssh knows about a captain repository: which GitHub organisation
// it is in, what a safe repository name is, and how to read `git status` of a checkout.
package repo

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Production and development GitHub organisations of the captain repositories. A repository is
// named after its cluster (the FQDN).
const (
	ProductionOrg  = "production-captains"
	DevelopmentOrg = "development-captains"
)

// GitHubOrg is the organisation of the captain repositories for an AutoGlue endpoint: the
// production one for the hosted .com API, the development one for everything else (the .rocks
// API, a custom endpoint). The bash script tested the URL as text; this tests its host.
func GitHubOrg(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return DevelopmentOrg
	}
	host := strings.ToLower(u.Hostname())
	if host == "glueopshosted.com" || strings.HasSuffix(host, ".glueopshosted.com") {
		return ProductionOrg
	}
	return DevelopmentOrg
}

// nameRE is what a repository or organisation name may be: it is an argument of gh and git and
// a directory name, so nothing that could be an option, a path or a URL.
var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*\z`)

// ValidName reports whether s can be a repository or GitHub organisation name.
func ValidName(s string) bool {
	return nameRE.MatchString(s) && s != "." && s != ".." && !strings.HasSuffix(s, ".git")
}

// Status is what `git status --porcelain --branch` says about a checkout.
type Status struct {
	Branch      string `json:"branch"`
	Upstream    string `json:"upstream"`
	Uncommitted bool   `json:"uncommitted"` // changes in the tree or untracked files
	Ahead       int    `json:"ahead"`       // commits not pushed
	Behind      int    `json:"behind"`      // commits not pulled
}

// Clean reports whether nothing needs attention: no changes, nothing to push, nothing to pull.
func (s Status) Clean() bool { return !s.Uncommitted && s.Ahead == 0 && s.Behind == 0 }

var (
	aheadRE  = regexp.MustCompile(`\bahead (\d+)`)
	behindRE = regexp.MustCompile(`\bbehind (\d+)`)
)

// ParseStatus reads the output of `git status --porcelain --branch`. The branch line looks like
// "## main...origin/main [ahead 1, behind 2]": ahead and behind are read separately, because git
// writes them together when a branch has diverged (the bash script's pattern missed that case and
// called a diverged checkout up to date).
func ParseStatus(porcelain string) Status {
	var st Status
	for _, line := range strings.Split(porcelain, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case line == "":
		case strings.HasPrefix(line, "## "):
			head := strings.TrimPrefix(line, "## ")
			info := ""
			if i := strings.Index(head, " ["); i >= 0 && strings.HasSuffix(head, "]") {
				head, info = head[:i], head[i+2:len(head)-1]
			}
			st.Branch, st.Upstream, _ = strings.Cut(head, "...")
			if m := aheadRE.FindStringSubmatch(info); m != nil {
				st.Ahead, _ = strconv.Atoi(m[1])
			}
			if m := behindRE.FindStringSubmatch(info); m != nil {
				st.Behind, _ = strconv.Atoi(m[1])
			}
		default:
			st.Uncommitted = true
		}
	}
	return st
}
