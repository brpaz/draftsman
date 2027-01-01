// Package forgejo implements backend.Backend against the Forgejo REST API
// (api/v1). Forgejo is Gitea-derived, but its API was verified directly
// against a live Forgejo instance (codeberg.org) rather than assumed
// identical: same base path, same release field names
// (tag_name/name/body/draft), same "Authorization: token <t>" auth scheme,
// same page/limit list pagination — so the adapter logic mirrors
// internal/backend/gitea.
package forgejo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/brpaz/draftsman/internal/backend"
	"github.com/brpaz/draftsman/internal/commit"
)

// maxListPages bounds how many pages of releases UpsertDraft will scan
// looking for an existing release matching a tag, so a repo with an
// unexpectedly huge release history fails loudly instead of looping forever.
const maxListPages = 20

// Client implements backend.Backend against a Forgejo instance's REST API.
type Client struct {
	baseURL, owner, repo, token string
	httpClient                  *http.Client
}

var _ backend.Backend = (*Client)(nil)

// New returns a Client for owner/repo against the Forgejo instance at
// baseURL (e.g. "https://codeberg.org" — no trailing slash or "/api/v1"
// suffix needed, New adds it). Forgejo is self-hosted, so baseURL is
// always required.
func New(baseURL, owner, repo, token string) *Client {
	return &Client{
		baseURL:    strings.TrimSuffix(baseURL, "/"),
		owner:      owner,
		repo:       repo,
		token:      token,
		httpClient: http.DefaultClient,
	}
}

type release struct {
	ID      int64  `json:"id"`
	TagName string `json:"tag_name"`
	Draft   bool   `json:"draft"`
}

// UpsertDraft implements backend.Backend.
func (c *Client) UpsertDraft(ctx context.Context, req backend.UpsertDraftRequest) error {
	existing, err := c.findReleaseByTag(ctx, req.Tag)
	if err != nil {
		return fmt.Errorf("finding existing release for tag %q: %w", req.Tag, err)
	}

	if existing == nil {
		return c.createDraft(ctx, req)
	}
	if !existing.Draft {
		return fmt.Errorf("release for tag %q already exists and is published, refusing to modify it", req.Tag)
	}
	return c.updateRelease(ctx, existing.ID, req)
}

// Publish implements backend.Backend: flips the draft release matching tag
// to published. As with GitHub/Gitea, the underlying git tag doesn't exist
// until this point; leaving target_commitish unset in the PATCH means
// Forgejo keeps whatever was set at draft-creation time (also left unset,
// which resolves to the default branch), so publish always tags the
// default branch's current state rather than a stale commitish.
func (c *Client) Publish(ctx context.Context, tag string) error {
	existing, err := c.findReleaseByTag(ctx, tag)
	if err != nil {
		return fmt.Errorf("finding release for tag %q: %w", tag, err)
	}
	if existing == nil {
		return fmt.Errorf("no draft release found for tag %q", tag)
	}
	if !existing.Draft {
		// Already published — publish is idempotent on repeated runs.
		return nil
	}
	return c.publishRelease(ctx, existing.ID)
}

// ResolvePR implements backend.Backend. Forgejo does expose a
// commits/{sha}/pull lookup, but per ADR-0001 it's confirmed to return the
// wrong PR in some cases — attaching an incorrect link is worse than
// attaching none, so this deliberately never calls it and always reports
// "not supported". Only ticket 05's text extraction (the "Reviewed-on:"
// trailer) applies for Forgejo.
func (c *Client) ResolvePR(_ context.Context, _ string) (commit.PRReference, bool, error) {
	return commit.PRReference{}, false, nil
}

// CommitURL implements backend.Backend, using baseURL as the instance's
// web root (same host as the API, just without the "/api/v1" prefix).
func (c *Client) CommitURL(sha string) string {
	return fmt.Sprintf("%s/%s/%s/commit/%s", c.baseURL, c.owner, c.repo, sha)
}

// PRURL implements backend.Backend.
func (c *Client) PRURL(number int) string {
	return fmt.Sprintf("%s/%s/%s/pulls/%d", c.baseURL, c.owner, c.repo, number)
}

// CompareURL implements backend.Backend.
func (c *Client) CompareURL(from, to string) string {
	return fmt.Sprintf("%s/%s/%s/compare/%s...%s", c.baseURL, c.owner, c.repo, from, to)
}

// GitRemoteURL implements backend.Backend. "oauth2" is the placeholder
// username Forgejo (a Gitea fork) documents for token-based HTTPS auth.
func (c *Client) GitRemoteURL() string {
	return backend.FormatGitRemoteURL(c.baseURL, "oauth2", c.token, c.owner+"/"+c.repo)
}

type pullRequest struct {
	Index   int    `json:"number"`
	HTMLURL string `json:"html_url"`
	Head    struct {
		Ref string `json:"ref"`
	} `json:"head"`
}

// UpsertReleasePR implements backend.Backend.
func (c *Client) UpsertReleasePR(ctx context.Context, req backend.UpsertReleasePRRequest) (backend.ReleasePR, error) {
	existing, err := c.findOpenPR(ctx, req.Branch)
	if err != nil {
		return backend.ReleasePR{}, fmt.Errorf("finding existing release PR for branch %q: %w", req.Branch, err)
	}
	if existing == nil {
		return c.createPR(ctx, req)
	}
	return c.updatePR(ctx, existing.Index, req)
}

// findOpenPR lists open PRs and filters client-side by head branch —
// Forgejo's "list a repo's pull requests" endpoint has no server-side head
// filter, same as Gitea's (Forgejo is Gitea-derived).
func (c *Client) findOpenPR(ctx context.Context, branch string) (*pullRequest, error) {
	for page := 1; page <= maxListPages; page++ {
		pulls, err := c.listOpenPRsPage(ctx, page)
		if err != nil {
			return nil, err
		}
		if len(pulls) == 0 {
			return nil, nil
		}
		for _, pr := range pulls {
			if pr.Head.Ref == branch {
				return &pr, nil
			}
		}
	}
	return nil, fmt.Errorf("exceeded %d pages scanning open pull requests for branch %q", maxListPages, branch)
}

func (c *Client) listOpenPRsPage(ctx context.Context, page int) ([]pullRequest, error) {
	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls?state=open&limit=100&page=%d", c.baseURL, c.owner, c.repo, page)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	c.setHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, unexpectedStatus(resp)
	}

	var pulls []pullRequest
	if err := json.NewDecoder(resp.Body).Decode(&pulls); err != nil {
		return nil, fmt.Errorf("decoding pulls: %w", err)
	}
	return pulls, nil
}

func (c *Client) createPR(ctx context.Context, req backend.UpsertReleasePRRequest) (backend.ReleasePR, error) {
	payload, err := json.Marshal(map[string]any{
		"title": req.Title,
		"body":  req.Body,
		"head":  req.Branch,
		"base":  req.Base,
	})
	if err != nil {
		return backend.ReleasePR{}, err
	}

	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls", c.baseURL, c.owner, c.repo)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return backend.ReleasePR{}, err
	}
	c.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return backend.ReleasePR{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated {
		return backend.ReleasePR{}, unexpectedStatus(resp)
	}

	var pr pullRequest
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return backend.ReleasePR{}, fmt.Errorf("decoding created PR: %w", err)
	}
	return backend.ReleasePR{Number: pr.Index, URL: pr.HTMLURL}, nil
}

func (c *Client) updatePR(ctx context.Context, index int, req backend.UpsertReleasePRRequest) (backend.ReleasePR, error) {
	payload, err := json.Marshal(map[string]any{
		"title": req.Title,
		"body":  req.Body,
	})
	if err != nil {
		return backend.ReleasePR{}, err
	}

	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/pulls/%d", c.baseURL, c.owner, c.repo, index)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, bytes.NewReader(payload))
	if err != nil {
		return backend.ReleasePR{}, err
	}
	c.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return backend.ReleasePR{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return backend.ReleasePR{}, unexpectedStatus(resp)
	}

	var pr pullRequest
	if err := json.NewDecoder(resp.Body).Decode(&pr); err != nil {
		return backend.ReleasePR{}, fmt.Errorf("decoding updated PR: %w", err)
	}
	return backend.ReleasePR{Number: pr.Index, URL: pr.HTMLURL}, nil
}

// CreateRelease implements backend.Backend.
func (c *Client) CreateRelease(ctx context.Context, tag, releaseNameArg, body string) error {
	name := releaseNameArg
	if name == "" {
		name = tag
	}

	payload, err := json.Marshal(map[string]any{
		"tag_name": tag,
		"name":     name,
		"body":     body,
		"draft":    false,
	})
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/releases", c.baseURL, c.owner, c.repo)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	c.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated {
		return unexpectedStatus(resp)
	}
	return nil
}

// ResolveAuthor implements backend.Backend. Unlike GitHub's "get a commit"
// endpoint, no Forgejo endpoint returning a commit's linked account has
// been verified against a live instance — per ADR-0001, this always
// reports "not supported" rather than attempting an unverified lookup.
func (c *Client) ResolveAuthor(_ context.Context, _ string) (backend.AuthorReference, bool, error) {
	return backend.AuthorReference{}, false, nil
}

// findReleaseByTag looks for a release matching tag. Draft releases have
// no underlying git tag yet, so — same as the GitHub/Gitea adapters —
// this lists releases and filters client-side rather than using a
// get-by-tag endpoint.
func (c *Client) findReleaseByTag(ctx context.Context, tag string) (*release, error) {
	for page := 1; page <= maxListPages; page++ {
		releases, err := c.listReleasesPage(ctx, page)
		if err != nil {
			return nil, err
		}
		if len(releases) == 0 {
			return nil, nil
		}
		for _, r := range releases {
			if r.TagName == tag {
				return &r, nil
			}
		}
	}
	return nil, fmt.Errorf("exceeded %d pages scanning releases for tag %q", maxListPages, tag)
}

func (c *Client) listReleasesPage(ctx context.Context, page int) ([]release, error) {
	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/releases?limit=100&page=%d", c.baseURL, c.owner, c.repo, page)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	c.setHeaders(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, unexpectedStatus(resp)
	}

	var releases []release
	if err := json.NewDecoder(resp.Body).Decode(&releases); err != nil {
		return nil, fmt.Errorf("decoding releases: %w", err)
	}
	return releases, nil
}

func (c *Client) createDraft(ctx context.Context, req backend.UpsertDraftRequest) error {
	payload, err := json.Marshal(map[string]any{
		"tag_name": req.Tag,
		"name":     releaseName(req),
		"body":     req.Body,
		"draft":    true,
	})
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/releases", c.baseURL, c.owner, c.repo)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	c.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated {
		return unexpectedStatus(resp)
	}
	return nil
}

// updateRelease re-supplies tag_name on every update — omitting it resets
// a still-draft release's tag to the backend's "untagged-<hash>" placeholder.
func (c *Client) updateRelease(ctx context.Context, id int64, req backend.UpsertDraftRequest) error {
	payload, err := json.Marshal(map[string]any{
		"tag_name": req.Tag,
		"name":     releaseName(req),
		"body":     req.Body,
	})
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/releases/%d", c.baseURL, c.owner, c.repo, id)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	c.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return unexpectedStatus(resp)
	}
	return nil
}

func (c *Client) publishRelease(ctx context.Context, id int64) error {
	payload, err := json.Marshal(map[string]any{"draft": false})
	if err != nil {
		return err
	}

	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/releases/%d", c.baseURL, c.owner, c.repo, id)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	c.setHeaders(httpReq)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return unexpectedStatus(resp)
	}
	return nil
}

func releaseName(req backend.UpsertDraftRequest) string {
	if req.Name != "" {
		return req.Name
	}
	return req.Tag
}

// setHeaders sets Forgejo's token auth scheme — "Authorization: token
// <token>", same as Gitea's, distinct from GitHub's "Bearer <token>".
func (c *Client) setHeaders(req *http.Request) {
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
}

func unexpectedStatus(resp *http.Response) error {
	body, _ := io.ReadAll(resp.Body)
	return fmt.Errorf("unexpected status %d: %s", resp.StatusCode, string(body))
}
