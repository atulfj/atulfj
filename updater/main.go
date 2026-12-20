package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"text/template"
	"time"

	"golang.org/x/xerrors"
)

const (
	githubUser  = "atulfj"
	reposToShow = 5
)

var graphQLURL = "https://api.github.com/graphql"

func main() {
	ctx := context.Background()

	repos, err := getTopRepos(ctx, githubUser, reposToShow)
	if err != nil {
		fail(err)
	}

	err = renderTemplateToStdout(&READMEData{Username: githubUser, Repos: repos})
	if err != nil {
		fail(err)
	}
}

//////////////////////////////////////////////////////////////////////////////
//
//
//
// Private
//
//
//
//////////////////////////////////////////////////////////////////////////////

// A backoff schedule for when and how often to retry failed HTTP requests. The
// first element is the time to wait after the first failure, the second the
// time to wait after the second failure, etc. After reaching the last element,
// retries stop and the request is considered failed.
var backoffSchedule = []time.Duration{
	1 * time.Second,
	3 * time.Second,
	10 * time.Second,
}

var localLocation = mustLocation("Asia/Kolkata")

// Commit is a single commit as returned by the GitHub commit search API.
type Commit struct {
	Message    string
	Repository string
	URL        string
	Committed  time.Time
}

// Repo is a repository along with how many commits the user made to it.
type Repo struct {
	Description string
	Name        string
	URL         string
	Commits     int
}

// READMEData is a struct containing all the information necessary to render a
// new version of `README.md`.
type READMEData struct {
	Commits  []*Commit
	Repos    []*Repo
	Username string
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "Error during execution:\n%v\n", err)
	os.Exit(1)
}

func formatTimeLocal(t time.Time) string {
	return t.In(localLocation).Format("2006-01-02")
}

const topReposQuery = `
query($login: String!, $from: DateTime!, $to: DateTime!) {
  user(login: $login) {
    contributionsCollection(from: $from, to: $to) {
      commitContributionsByRepository(maxRepositories: 100) {
        repository { nameWithOwner url description isPrivate }
        contributions { totalCount }
      }
    }
  }
}`

type topReposResponse struct {
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
	Data struct {
		User struct {
			ContributionsCollection struct {
				CommitContributionsByRepository []struct {
					Repository struct {
						NameWithOwner string `json:"nameWithOwner"`
						URL           string `json:"url"`
						Description   string `json:"description"`
						IsPrivate     bool   `json:"isPrivate"`
					} `json:"repository"`
					Contributions struct {
						TotalCount int `json:"totalCount"`
					} `json:"contributions"`
				} `json:"commitContributionsByRepository"`
			} `json:"contributionsCollection"`
		} `json:"user"`
	} `json:"data"`
}

// Returns the repositories the user has made the most commits to over the last
// year. Uses the GraphQL API, which requires a token (GITHUB_TOKEN).
func getTopRepos(ctx context.Context, user string, limit int) ([]*Repo, error) {
	if os.Getenv("GITHUB_TOKEN") == "" {
		return nil, xerrors.New("GITHUB_TOKEN must be set to query the GraphQL API")
	}

	// The API caps a contributions window at one year.
	to := time.Now().UTC()
	from := to.AddDate(0, 0, -364)

	payload, err := json.Marshal(map[string]any{
		"query": topReposQuery,
		"variables": map[string]string{
			"login": user,
			"from":  from.Format(time.RFC3339),
			"to":    to.Format(time.RFC3339),
		},
	})
	if err != nil {
		return nil, xerrors.Errorf("error marshaling GraphQL request: %w", err)
	}

	resp, body, err := getURLDataWithRetries(ctx, http.MethodPost, graphQLURL, payload) //nolint:bodyclose
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != http.StatusOK {
		return nil, xerrors.Errorf("non-200 status code from GraphQL: %d: %s",
			resp.StatusCode, string(body))
	}

	var parsed topReposResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, xerrors.Errorf("error unmarshaling GraphQL JSON: %w", err)
	}

	if len(parsed.Errors) > 0 {
		return nil, xerrors.Errorf("GraphQL error: %s", parsed.Errors[0].Message)
	}

	var repos []*Repo
	for _, item := range parsed.Data.User.ContributionsCollection.CommitContributionsByRepository {
		if item.Repository.IsPrivate {
			continue
		}

		// skip this repo
		if strings.EqualFold(item.Repository.NameWithOwner, user+"/"+user) {
			continue
		}

		repos = append(repos, &Repo{
			Commits:     item.Contributions.TotalCount,
			Description: item.Repository.Description,
			Name:        item.Repository.NameWithOwner,
			URL:         item.Repository.URL,
		})
	}

	sort.SliceStable(repos, func(i, j int) bool { return repos[i].Commits > repos[j].Commits })

	if len(repos) > limit {
		repos = repos[:limit]
	}

	return repos, nil
}

// Gets data at a URL. Connects and reads the entire response string, but
// notably does not check for problems with bad status codes.
func getURLData(ctx context.Context, method, url string, reqBody []byte) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(reqBody))
	if err != nil {
		return nil, nil, xerrors.Errorf("error creating request: %w", err)
	}

	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "readme-updater")

	// Optional: the Action passes a token for a much higher rate limit.
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, xerrors.Errorf("error fetching URL '%s': %w", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, xerrors.Errorf("error reading response body from URL '%s': %w", url, err)
	}

	return resp, body, nil
}

func getURLDataWithRetries(ctx context.Context, method, url string, reqBody []byte) (*http.Response, []byte, error) {
	var body []byte
	var err error
	var resp *http.Response

	for _, backoff := range backoffSchedule {
		resp, body, err = getURLData(ctx, method, url, reqBody)

		if err == nil {
			break
		}

		fmt.Fprintf(os.Stderr, "Request error: %+v\n", err)
		fmt.Fprintf(os.Stderr, "Retrying in %v\n", backoff)
		time.Sleep(backoff)
	}

	// All retries failed
	if err != nil {
		return nil, nil, err
	}

	return resp, body, nil
}

func mustLocation(locationName string) *time.Location {
	locatio, err := time.LoadLocation(locationName)
	if err != nil {
		panic(err)
	}
	return locatio
}

func renderTemplateToStdout(readmeData *READMEData) error {
	readmeTemplate := template.Must(
		template.New("").Funcs(template.FuncMap{
			"FormatTimeLocal": formatTimeLocal,
			"HTMLEscape":      template.HTMLEscapeString,
		}).ParseFiles("README.md.tmpl"),
	)

	err := readmeTemplate.ExecuteTemplate(os.Stdout, "README.md.tmpl", readmeData)
	if err != nil {
		return xerrors.Errorf("error rendering README.md template: %w", err)
	}

	return nil
}
