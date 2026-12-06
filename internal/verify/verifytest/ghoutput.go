package verifytest

import (
	"encoding/json"

	"github.com/code6x/pullgate/internal/verify"
)

// GHOutput is the JSON output of "gh attestation verify --format json"
// for a statement and a certificate with the claims c: the fake bundle
// that the fake gh prints.
func GHOutput(c verify.Claims) []byte {
	type cert struct {
		Issuer                     string `json:"issuer"`
		SubjectAlternativeName     string `json:"subjectAlternativeName"`
		SourceRepositoryURI        string `json:"sourceRepositoryURI"`
		SourceRepositoryIdentifier string `json:"sourceRepositoryIdentifier"`
		BuildSignerURI             string `json:"buildSignerURI"`
		SourceRepositoryRef        string `json:"sourceRepositoryRef"`
		RunnerEnvironment          string `json:"runnerEnvironment"`
	}
	type subject struct {
		Name   string            `json:"name"`
		Digest map[string]string `json:"digest"`
	}
	var r [1]struct {
		VerificationResult struct {
			Statement struct {
				PredicateType string    `json:"predicateType"`
				Subject       []subject `json:"subject"`
			} `json:"statement"`
			Signature struct {
				Certificate cert `json:"certificate"`
			} `json:"signature"`
		} `json:"verificationResult"`
	}
	v := &r[0].VerificationResult
	v.Statement.PredicateType = c.PredicateType
	v.Statement.Subject = []subject{{c.SubjectName, map[string]string{"sha256": c.SubjectSHA256}}}
	repo := ""
	if c.Repository != "" {
		repo = "https://github.com/" + c.Repository
	}
	v.Signature.Certificate = cert{c.Issuer, c.Identity, repo, c.RepositoryID, c.Workflow, c.Ref, c.Runner}
	b, _ := json.Marshal(r)
	return b
}
