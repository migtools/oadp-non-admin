/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package function

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// The credential of a NonAdminBackupStorageLocation is written by a non-admin
// user, copied into the OADP namespace and then read by Velero, its plugins,
// node-agent and data mover pods, all running with Velero's identity. Cloud
// credential files support more than static keys: AWS shared config can run a
// command (credential_process) or read local files (web_identity_token_file),
// GCP external_account credentials can read local files or URLs, and the Azure
// credential file can point at a certificate file on disk. Any of these would
// let a non-admin user execute commands or read files with Velero's privileges.
//
// Only static credentials are therefore accepted. The parsing below mirrors how
// each consumer reads the file, and is stricter wherever the formats allow
// constructs that are not needed for static credentials.

const (
	veleroProviderPrefix = "velero.io/"
	providerAWS          = "aws"
	providerAzure        = "azure"
	providerGCP          = "gcp"

	// azureStorageAccountKeyEnvVarConfig is the BSL config key that names the
	// credential file entry holding the Azure storage account access key.
	azureStorageAccountKeyEnvVarConfig = "storageAccountKeyEnvVar"

	gcpServiceAccountType = "service_account"
)

// InvalidCredentialError reports that the credential referenced by a
// NonAdminBackupStorageLocation is not allowed. Callers must not sync such a
// credential to the OADP namespace.
type InvalidCredentialError struct {
	Reason string
}

func (e *InvalidCredentialError) Error() string {
	return "NonAdminBackupStorageLocation credential is not allowed: " + e.Reason
}

// IsInvalidCredentialError reports whether err is, or wraps, an InvalidCredentialError.
func IsInvalidCredentialError(err error) bool {
	var invalid *InvalidCredentialError
	return errors.As(err, &invalid)
}

func invalidCredential(format string, args ...any) error {
	return &InvalidCredentialError{Reason: fmt.Sprintf(format, args...)}
}

// allowedAWSCredentialKeys are the only keys accepted in an AWS credential file.
// Keys are compared in lower case, as the AWS SDK normalizes them.
var allowedAWSCredentialKeys = map[string]struct{}{
	"aws_access_key_id":     {},
	"aws_secret_access_key": {},
	"aws_session_token":     {},
	"region":                {},
}

// allowedAzureCredentialKeys are the credential file entries Velero reads for
// Azure, except AZURE_CLIENT_CERTIFICATE_PATH, which makes Velero read a file
// from its own filesystem. AZURE_CLIENT_CERTIFICATE carries the certificate
// inline instead.
var allowedAzureCredentialKeys = map[string]struct{}{
	"AZURE_SUBSCRIPTION_ID":               {},
	"AZURE_RESOURCE_GROUP":                {},
	"AZURE_CLOUD_NAME":                    {},
	"AZURE_STORAGE_KEY":                   {},
	"AZURE_ADDITIONALLY_ALLOWED_TENANTS":  {},
	"AZURE_TENANT_ID":                     {},
	"AZURE_CLIENT_ID":                     {},
	"AZURE_CLIENT_SECRET":                 {},
	"AZURE_CLIENT_CERTIFICATE":            {},
	"AZURE_CLIENT_CERTIFICATE_PASSWORD":   {},
	"AZURE_CLIENT_SEND_CERTIFICATE_CHAIN": {},
	"AZURE_USERNAME":                      {},
	"AZURE_PASSWORD":                      {},
}

// deniedAzureCredentialKeys may never appear in an Azure credential file, even
// when named by storageAccountKeyEnvVar.
var deniedAzureCredentialKeys = map[string]struct{}{
	"AZURE_CLIENT_CERTIFICATE_PATH": {},
}

// ValidateNonAdminBslCredential checks that data, the credential a non-admin
// user referenced from a NonAdminBackupStorageLocation, only contains static
// credentials for provider. bslConfig is the location's spec.config.
func ValidateNonAdminBslCredential(provider string, bslConfig map[string]string, data []byte) error {
	switch strings.TrimPrefix(strings.ToLower(strings.TrimSpace(provider)), veleroProviderPrefix) {
	case providerAWS:
		return validateAWSCredential(data)
	case providerAzure:
		return validateAzureCredential(data, bslConfig)
	case providerGCP:
		return validateGCPCredential(data)
	default:
		return invalidCredential("provider %q is not supported; supported providers are %s, %s and %s",
			provider, providerAWS, providerAzure, providerGCP)
	}
}

// validateAWSCredential accepts an AWS shared credentials file containing only
// profile sections and static credential keys.
//
// It follows the AWS SDK shared config parser: lines split on "\n", comments
// start with "#" or ";", keys are separated from values by "=" or ":" and are
// case-insensitive. Indented lines (sub-properties and continuations) and
// non-profile sections (for example "services" or "sso-session") are rejected.
func validateAWSCredential(data []byte) error {
	for i, rawLine := range strings.Split(string(data), "\n") {
		lineNumber := i + 1
		line := strings.TrimSuffix(rawLine, "\r")

		if strings.TrimSpace(line) == "" {
			continue
		}
		trimmedLeft := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmedLeft, "#") || strings.HasPrefix(trimmedLeft, ";") {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			return invalidCredential("aws credential line %d: indented lines are not allowed", lineNumber)
		}

		if section, ok := awsProfileSection(line); ok {
			if err := validateAWSProfileSection(section); err != nil {
				return invalidCredential("aws credential line %d: %s", lineNumber, err)
			}
			continue
		}

		key, ok := awsPropertyKey(line)
		if !ok {
			return invalidCredential("aws credential line %d: unrecognized content", lineNumber)
		}
		if _, allowed := allowedAWSCredentialKeys[key]; !allowed {
			return invalidCredential("aws credential line %d: key %q is not allowed; allowed keys are %s",
				lineNumber, key, sortedKeys(allowedAWSCredentialKeys))
		}
	}
	return nil
}

// awsProfileSection returns the content between the brackets of a section
// header line, using the same comment handling as the AWS SDK.
func awsProfileSection(line string) (string, bool) {
	header, _, _ := strings.Cut(line, "#")
	header, _, _ = strings.Cut(header, ";")
	header = strings.TrimSpace(header)
	if len(header) < 2 || header[0] != '[' || header[len(header)-1] != ']' {
		return "", false
	}
	return strings.TrimSpace(header[1 : len(header)-1]), true
}

// validateAWSProfileSection allows "[default]", "[name]" and "[profile name]".
func validateAWSProfileSection(section string) error {
	fields := strings.FieldsFunc(section, func(r rune) bool { return r == ' ' || r == '\t' })
	switch {
	case len(fields) == 1:
		return nil
	case len(fields) == 2 && fields[0] == "profile":
		return nil
	default:
		return fmt.Errorf("section [%s] is not allowed; only profile sections are supported", section)
	}
}

// awsPropertyKey extracts the key of a property line the same way the AWS SDK
// does, returning it in lower case.
func awsPropertyKey(line string) (string, bool) {
	trimmed := line
	for _, marker := range []string{" #", " ;", "\t#", "\t;"} {
		trimmed, _, _ = strings.Cut(trimmed, marker)
	}
	trimmed = strings.TrimRight(trimmed, " \t")

	separator := "="
	equalsIndex := strings.Index(trimmed, "=")
	colonIndex := strings.Index(trimmed, ":")
	if equalsIndex == -1 || (colonIndex != -1 && colonIndex < equalsIndex) {
		separator = ":"
	}
	key, _, found := strings.Cut(trimmed, separator)
	key = strings.TrimSpace(key)
	if !found || key == "" {
		return "", false
	}
	return strings.ToLower(key), true
}

// validateAzureCredential accepts a Velero Azure credential file containing
// only known static credential entries, plus the entry named by the
// storageAccountKeyEnvVar BSL config, if set.
//
// It follows Velero's dotenv parser: lines are trimmed, "#" starts a comment
// outside quotes, an optional "export " prefix is ignored and keys are
// separated from values by "=" or ":".
func validateAzureCredential(data []byte, bslConfig map[string]string) error {
	allowed := make(map[string]struct{}, len(allowedAzureCredentialKeys)+1)
	for key := range allowedAzureCredentialKeys {
		allowed[key] = struct{}{}
	}
	if name := bslConfig[azureStorageAccountKeyEnvVarConfig]; name != "" {
		if _, denied := deniedAzureCredentialKeys[name]; denied {
			return invalidCredential("spec.config.%s can not be %q", azureStorageAccountKeyEnvVarConfig, name)
		}
		allowed[name] = struct{}{}
	}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, ok := dotenvKey(stripDotenvInlineComment(line))
		if !ok {
			return invalidCredential("azure credential line %d: unrecognized content", lineNumber)
		}
		if _, isDenied := deniedAzureCredentialKeys[key]; isDenied {
			return invalidCredential("azure credential line %d: key %q is not allowed", lineNumber, key)
		}
		if _, isAllowed := allowed[key]; !isAllowed {
			return invalidCredential("azure credential line %d: key %q is not allowed; allowed keys are %s",
				lineNumber, key, sortedKeys(allowed))
		}
	}
	if err := scanner.Err(); err != nil {
		return invalidCredential("azure credential could not be read: %v", err)
	}
	return nil
}

// stripDotenvInlineComment removes a "#" comment that is outside quotes,
// matching Velero's dotenv parser.
func stripDotenvInlineComment(line string) string {
	inSingle, inDouble := false, false
	for i, r := range line {
		switch r {
		case '\'':
			if !inDouble {
				inSingle = !inSingle
			}
		case '"':
			if !inSingle {
				inDouble = !inDouble
			}
		case '#':
			if !inSingle && !inDouble {
				return strings.TrimSpace(line[:i])
			}
		}
	}
	return line
}

// dotenvKey extracts the key of a dotenv line the same way Velero's dotenv
// parser does.
func dotenvKey(line string) (string, bool) {
	if strings.HasPrefix(line, "export ") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
	}
	separator := strings.Index(line, "=")
	colon := strings.Index(line, ":")
	if separator == -1 || (colon != -1 && colon < separator) {
		separator = colon
	}
	if separator == -1 {
		return "", false
	}
	key := strings.TrimSpace(line[:separator])
	return key, key != ""
}

// validateGCPCredential accepts only GCP service account key files.
//
// The type field is decoded into a struct, like the Google auth libraries do,
// so case-insensitive and duplicate JSON keys resolve to the same value they
// would there.
func validateGCPCredential(data []byte) error {
	var credential struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &credential); err != nil {
		return invalidCredential("gcp credential is not valid JSON: %v", err)
	}
	if credential.Type != gcpServiceAccountType {
		return invalidCredential("gcp credential type %q is not allowed; only %q credentials are supported",
			credential.Type, gcpServiceAccountType)
	}
	return nil
}

func sortedKeys(set map[string]struct{}) string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return strings.Join(keys, ", ")
}
