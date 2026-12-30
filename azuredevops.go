//nolint:wsl_v5 // extensive whitespace linting would require significant refactoring
package githosts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/hashicorp/go-retryablehttp"
	"gitlab.com/tozd/go/errors"
)

const (
	AzureDevOpsProviderName           = "AzureDevOps"
	azureDevOpsDomain                 = "dev.azure.com"
	envAzureDevOpsUserName            = "AZURE_DEVOPS_USERNAME"
	msgSkipAzureDevOpsUserNameMissing = "Skipping Azure DevOps test as " + envAzureDevOpsUserName + " is missing"
	azureDevOpsEnvVarWorkerDelay      = "AZURE_DEVOPS_WORKER_DELAY"
	azureDevOpsEnvVarMaxConcurrent    = "AZURE_DEVOPS_MAX_CONCURRENT"
	azureDevOpsDefaultWorkerDelay     = 500
)

func (ad *AzureDevOpsHost) Backup() ProviderBackupResult {
	if ad.BackupDir == "" {
		logger.Print(msgBackupSkippedNoDir)

		return ProviderBackupResult{
			BackupResults: nil,
			Error:         errors.New(msgBackupDirNotSpecified),
		}
	}

	maxConcurrent := maxConcurrentFromEnv(azureDevOpsEnvVarMaxConcurrent, defaultMaxConcurrentOther)

	repoDesc, err := ad.describeRepos()
	if err != nil {
		return ProviderBackupResult{
			BackupResults: nil,
			Error:         err,
		}
	}

	jobs := make(chan repository, len(repoDesc.Repos))
	results := make(chan RepoBackupResults, maxConcurrent)

	for w := 1; w <= maxConcurrent; w++ {
		go azureDevOpsWorker(WorkerConfig{
			LogLevel:             ad.LogLevel,
			BackupDir:            ad.BackupDir,
			DiffRemoteMethod:     ad.DiffRemoteMethod,
			BackupsToKeep:        ad.BackupsToRetain,
			BackupLFS:            ad.BackupLFS,
			DefaultDelay:         azureDevOpsDefaultWorkerDelay,
			DelayEnvVar:          azureDevOpsEnvVarWorkerDelay,
			Secrets:              []string{ad.PAT},
			SetupRepo:            func(repo *repository) { repo.Auth = ad.cloneAuth() },
			EncryptionPassphrase: ad.EncryptionPassphrase,
		}, jobs, results)
	}

	for x := range repoDesc.Repos {
		repo := repoDesc.Repos[x]
		jobs <- repo
	}

	close(jobs)

	var providerBackupResults ProviderBackupResult

	for a := 1; a <= len(repoDesc.Repos); a++ {
		res := <-results
		if res.Error != nil {
			logger.Printf("Azure DevOps backup failed for repository: %+v", res.Error)
		}

		providerBackupResults.BackupResults = append(providerBackupResults.BackupResults, res)
	}

	return providerBackupResults
}

func azureDevOpsWorker(config WorkerConfig, jobs <-chan repository, results chan<- RepoBackupResults) {
	for repo := range jobs {
		// Set up authentication for the repo
		if config.SetupRepo != nil {
			config.SetupRepo(&repo)
		}

		err := processBackup(processBackupInput{
			LogLevel:             config.LogLevel,
			Repo:                 repo,
			BackupDIR:            config.BackupDir,
			BackupsToKeep:        config.BackupsToKeep,
			DiffRemoteMethod:     config.DiffRemoteMethod,
			BackupLFS:            config.BackupLFS,
			Secrets:              config.Secrets,
			EncryptionPassphrase: config.EncryptionPassphrase,
		})
		results <- repoBackupResult(repo, err)

		// Add delay between repository backups to prevent rate limiting
		delay := config.DefaultDelay
		if config.DelayEnvVar != "" {
			if envDelay, sErr := strconv.Atoi(os.Getenv(config.DelayEnvVar)); sErr == nil {
				delay = envDelay
			}
		}

		time.Sleep(time.Duration(delay) * time.Millisecond)
	}
}

func NewAzureDevOpsHost(input NewAzureDevOpsHostInput) (*AzureDevOpsHost, error) {
	setLoggerPrefix(input.Caller)

	switch {
	case input.BackupDir == "":
		return nil, errors.New(msgBackupDirNotSpecified)
	case input.UserName == "":
		return nil, errors.New("username not specified")
	case input.PAT == "":
		return nil, errors.New("personal access token not specified")
	case len(input.Orgs) == 0:
		return nil, errors.New("no organizations specified")
	}

	diffRemoteMethod, err := getDiffRemoteMethod(input.DiffRemoteMethod)
	if err != nil {
		return nil, err
	}

	if diffRemoteMethod == "" {
		logger.Printf("%s: %s", msgUsingDefaultDiffRemoteMethod, defaultRemoteMethod)
		diffRemoteMethod = defaultRemoteMethod
	} else {
		logger.Printf("%s: %s", msgUsingDiffRemoteMethod, diffRemoteMethod)
	}

	httpClient := input.HTTPClient
	if httpClient == nil {
		httpClient = getHTTPClient()
	}

	return &AzureDevOpsHost{
		Caller:               input.Caller,
		HttpClient:           httpClient,
		Provider:             AzureDevOpsProviderName,
		PAT:                  input.PAT,
		Orgs:                 input.Orgs,
		UserName:             input.UserName,
		DiffRemoteMethod:     diffRemoteMethod,
		BackupDir:            input.BackupDir,
		BackupsToRetain:      input.BackupsToRetain,
		LogLevel:             input.LogLevel,
		BackupLFS:            input.BackupLFS,
		EncryptionPassphrase: input.EncryptionPassphrase,
	}, nil
}

func (ad *AzureDevOpsHost) describeRepos() (describeReposOutput, errors.E) {
	listed, err := ad.ListOwnRepos(context.Background())
	if err != nil {
		return describeReposOutput{}, errors.WithStack(err)
	}

	repos := make([]repository, 0, len(listed))
	for _, repo := range listed {
		repos = append(repos, repository{
			Name:              repo.Name,
			Owner:             repo.Owner,
			PathWithNameSpace: repo.PathWithNamespace,
			Domain:            repo.Domain,
			HTTPSUrl:          repo.CloneURL,
		})
	}

	return describeReposOutput{Repos: repos}, nil
}

type NewAzureDevOpsHostInput struct {
	HTTPClient           *retryablehttp.Client
	Caller               string
	BackupDir            string
	DiffRemoteMethod     string
	UserName             string
	PAT                  string
	Orgs                 []string
	BackupsToRetain      int
	LogLevel             int
	BackupLFS            bool
	EncryptionPassphrase string
}

type AzureDevOpsHost struct {
	Caller               string
	HttpClient           *retryablehttp.Client
	Provider             string
	PAT                  string
	Orgs                 []string
	UserName             string
	DiffRemoteMethod     string
	BackupDir            string
	BackupsToRetain      int
	LogLevel             int
	BackupLFS            bool
	EncryptionPassphrase string
}

func AddBasicAuthToURL(originalURL, username, password string) (string, error) {
	parsedURL, err := url.Parse(originalURL)
	if err != nil {
		return "", fmt.Errorf("error parsing URL: %w", err)
	}

	parsedURL.User = url.UserPassword(username, password)

	return parsedURL.String(), nil
}

type AzureDevOpsRepo struct {
	Id            string  `json:"id"`
	Url           string  `json:"url"`
	Name          string  `json:"name"`
	Size          int64   `json:"size"`
	SshUrl        string  `json:"sshUrl"`
	WebUrl        string  `json:"webUrl"`
	Project       Project `json:"project"`
	RemoteUrl     string  `json:"remoteUrl"`
	DefaultBranch string  `json:"defaultBranch"`
}

type Project struct {
	Id             string    `json:"id"`
	Url            string    `json:"url"`
	Name           string    `json:"name"`
	State          string    `json:"state"`
	Revision       int       `json:"revision"`
	Visibility     string    `json:"visibility"`
	Description    string    `json:"description"`
	LastUpdateTime time.Time `json:"lastUpdateTime"`
}

type repoListBody struct {
	Value []AzureDevOpsRepo `json:"value"`
}

func generateBasicAuth(userName string, pat string) string {
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%s:%s", userName, pat)))
}

// Azure DevOps can return a 203 sign-in page when the PAT is invalid.
func azureDevOpsResponseError(status int, what string) errors.E {
	switch status {
	case http.StatusOK:
		return nil
	case http.StatusNonAuthoritativeInfo, http.StatusUnauthorized:
		return errors.Errorf("Azure DevOps authentication failed getting %s (HTTP %d)", what, status)
	case http.StatusForbidden:
		return errors.Errorf("Azure DevOps access denied getting %s (HTTP 403)", what)
	case http.StatusNotFound:
		return errors.Errorf("Azure DevOps %s not found (HTTP 404)", what)
	default:
		return errors.Errorf("failed to get Azure DevOps %s (HTTP %d)", what, status)
	}
}

func ListAllRepositories(httpClient *retryablehttp.Client, basicAuth, projectName, orgName string) ([]AzureDevOpsRepo, error) {
	return listAllRepositoriesWithURL(httpClient, basicAuth, projectName, orgName,
		fmt.Sprintf("https://%s", azureDevOpsDomain))
}

func listAllRepositoriesWithURL(httpClient *retryablehttp.Client, basicAuth, projectName, orgName, baseURL string) ([]AzureDevOpsRepo, error) {
	req, err := retryablehttp.NewRequest(http.MethodGet,
		fmt.Sprintf("%s/%s/%s/_apis/git/repositories", baseURL, orgName, projectName), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Add(HeaderAccept, ContentTypeJSON)
	req.Header.Add(HeaderAuthorization, AuthPrefixBasic+basicAuth)

	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", err)
	}

	defer resp.Body.Close()

	if statusErr := azureDevOpsResponseError(resp.StatusCode, "repositories"); statusErr != nil {
		return nil, statusErr
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	r := &repoListBody{}

	if err = json.Unmarshal(body, r); err != nil {
		return nil, fmt.Errorf("failed to unmarshall json: %w", err)
	}

	if r.Value == nil {
		return nil, fmt.Errorf("invalid Azure DevOps repository response: missing value array")
	}

	return r.Value, nil
}
