// Copyright IBM Corp. 2014, 2026
// SPDX-License-Identifier: BUSL-1.1

package stacksce

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"

	"github.com/apparentlymart/go-versions/versions"
	"github.com/hashicorp/go-retryablehttp"
	"github.com/hashicorp/go-slug/sourceaddrs"
	"github.com/hashicorp/go-slug/sourcebundle"
	"github.com/hashicorp/jsonapi"
	tfaddr "github.com/hashicorp/terraform-registry-address"
	svchost "github.com/hashicorp/terraform-svchost"
	"github.com/hashicorp/terraform-svchost/disco"

	"github.com/hashicorp/terraform/internal/httpclient"
	"github.com/hashicorp/terraform/internal/logging"
)

const componentsServiceID = "components.v3"

// componentRegistryClient implements the parts of sourcebundle.RegistryClient
// that resolve component registry sources, using the same components.v3
// protocol as "terraform stacks init".
type componentRegistryClient struct {
	services *disco.Disco
	http     *retryablehttp.Client
}

func newComponentRegistryClient(services *disco.Disco) *componentRegistryClient {
	client := retryablehttp.NewClient()
	client.HTTPClient = httpclient.New()
	client.RetryMax = 3
	client.Logger = logging.HCLogger()
	return &componentRegistryClient{services: services, http: client}
}

type componentVersion struct {
	ID      string `jsonapi:"primary,component-versions"`
	Version string `jsonapi:"attr,version"`
}

func (c *componentRegistryClient) ComponentPackageVersions(ctx context.Context, pkg tfaddr.ComponentPackage) (sourcebundle.ComponentPackageVersionsResponse, error) {
	var ret sourcebundle.ComponentPackageVersionsResponse
	base, err := c.baseURL(pkg.Host)
	if err != nil {
		return ret, err
	}
	reqURL := base.JoinPath(url.PathEscape(pkg.Namespace), url.PathEscape(pkg.Name), "versions")

	// The versions endpoint is paginated; "next-page" is zero on the last
	// page.
	for page := 1; page != 0; {
		reqURL.RawQuery = url.Values{
			"page[number]": {strconv.Itoa(page)},
			"page[size]":   {"50"},
		}.Encode()
		body, err := c.get(ctx, reqURL, pkg)
		if err != nil {
			return ret, err
		}

		var meta struct {
			Meta struct {
				Pagination struct {
					NextPage int `json:"next-page"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(body, &meta); err != nil {
			return ret, fmt.Errorf("invalid response from component registry for %s: %w", pkg, err)
		}
		items, err := jsonapi.UnmarshalManyPayload(bytes.NewReader(body), reflect.TypeOf(new(componentVersion)))
		if err != nil {
			return ret, fmt.Errorf("invalid response from component registry for %s: %w", pkg, err)
		}
		for _, item := range items {
			v, err := versions.ParseVersion(item.(*componentVersion).Version)
			if err != nil {
				continue
			}
			ret.Versions = append(ret.Versions, sourcebundle.ComponentPackageInfo{Version: v})
		}
		page = meta.Meta.Pagination.NextPage
	}
	return ret, nil
}

func (c *componentRegistryClient) ComponentPackageSourceAddr(ctx context.Context, pkg tfaddr.ComponentPackage, version versions.Version) (sourcebundle.ComponentPackageSourceAddrResponse, error) {
	var ret sourcebundle.ComponentPackageSourceAddrResponse
	base, err := c.baseURL(pkg.Host)
	if err != nil {
		return ret, err
	}
	reqURL := base.JoinPath(url.PathEscape(pkg.Namespace), url.PathEscape(pkg.Name), url.PathEscape(version.String()), "download")

	resp, err := c.do(ctx, reqURL, pkg.Host)
	if err != nil {
		return ret, fmt.Errorf("failed to resolve %s %s: %w", pkg, version, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return ret, fmt.Errorf("component registry %s returned %s for %s %s", pkg.Host.ForDisplay(), resp.Status, pkg, version)
	}

	// As with module registries, the real location of the package is in the
	// X-Terraform-Get header, and may be relative to the request URL.
	location := resp.Header.Get("X-Terraform-Get")
	if location == "" {
		return ret, fmt.Errorf("component registry %s did not return a download location for %s %s", pkg.Host.ForDisplay(), pkg, version)
	}
	if strings.HasPrefix(location, "/") || strings.HasPrefix(location, "./") || strings.HasPrefix(location, "../") {
		rel, err := url.Parse(location)
		if err != nil {
			return ret, fmt.Errorf("invalid download location for %s %s: %w", pkg, version, err)
		}
		location = resp.Request.URL.ResolveReference(rel).String()
	}
	ret.SourceAddr, err = sourceaddrs.ParseRemoteSource(location)
	if err != nil {
		return ret, fmt.Errorf("invalid download location %q for %s %s: %w", location, pkg, version, err)
	}
	return ret, nil
}

func (c *componentRegistryClient) baseURL(host svchost.Hostname) (*url.URL, error) {
	if c.services == nil {
		return nil, fmt.Errorf("service discovery is not available")
	}
	services, err := c.services.Discover(host)
	if err != nil {
		return nil, fmt.Errorf("failed to discover services for %s: %w", host.ForDisplay(), err)
	}
	base, err := services.ServiceURL(componentsServiceID)
	if err != nil {
		if _, ok := err.(*disco.ErrServiceNotProvided); ok {
			return nil, fmt.Errorf("%s does not provide a component registry; component registry sources are available from HCP Terraform and Terraform Enterprise", host.ForDisplay())
		}
		return nil, fmt.Errorf("failed to discover the component registry for %s: %w", host.ForDisplay(), err)
	}
	return base, nil
}

func (c *componentRegistryClient) get(ctx context.Context, u *url.URL, pkg tfaddr.ComponentPackage) ([]byte, error) {
	resp, err := c.do(ctx, u, pkg.Host)
	if err != nil {
		return nil, fmt.Errorf("failed to look up versions of %s: %w", pkg, err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("component registry %s returned %s for %s; run \"terraform login %s\" to authenticate", pkg.Host.ForDisplay(), resp.Status, pkg, pkg.Host.ForDisplay())
	case http.StatusNotFound:
		return nil, fmt.Errorf("component %s was not found in its registry, or you don't have permission to read it; run \"terraform login %s\" if it is private", pkg, pkg.Host.ForDisplay())
	default:
		return nil, fmt.Errorf("component registry %s returned %s for %s", pkg.Host.ForDisplay(), resp.Status, pkg)
	}
	return io.ReadAll(resp.Body)
}

func (c *componentRegistryClient) do(ctx context.Context, u *url.URL, host svchost.Hostname) (*http.Response, error) {
	req, err := retryablehttp.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if creds, err := c.services.CredentialsForHost(host); err == nil && creds != nil {
		creds.PrepareRequest(req.Request)
	}
	return c.http.Do(req)
}
