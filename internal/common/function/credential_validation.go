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
// credential files support more than static keys, such as credential sources
// backed by processes, local files or URLs, which are not appropriate for
// credentials supplied by non-admin users.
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

	// awsProfileConfig is the BSL config key that selects the AWS profile.
	awsProfileConfig  = "profile"
	awsDefaultProfile = "default"

	awsAccessKeyIDKey     = "aws_access_key_id"
	awsSecretAccessKeyKey = "aws_secret_access_key" // #nosec G101 -- credential file key name, not a credential

	azureTenantIDKey          = "AZURE_TENANT_ID"
	azureClientIDKey          = "AZURE_CLIENT_ID"
	azureClientSecretKey      = "AZURE_CLIENT_SECRET" // #nosec G101 -- credential file key name, not a credential
	azureClientCertificateKey = "AZURE_CLIENT_CERTIFICATE"

	gcpServiceAccountType = "service_account"

	// The constants below name values that the revive add-constant rule would
	// otherwise flag on oadp-1.5, where the rule is not excluded as it is on
	// oadp-dev.
	emptyString    = ""
	iniCommentHash = "#"

	keyValueSeparatorEquals = "="
	keyValueSeparatorColon  = ":"

	profileSectionFieldCount   = 2 // "[profile name]" has two fields
	minimumSectionHeaderLength = 2 // "[" + name + "]"
	minimumQuotedValueLength   = 2 // opening and closing quote

	doubleQuote = "\""
	singleQuote = "'"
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
		return validateAWSCredential(data, bslConfig)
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
// profile sections and static credential keys, and requires the profile Velero
// uses to provide an access key and secret key. Without them the AWS SDK falls
// back to other credential sources, such as the pod's own cloud identity.
//
// It follows the AWS SDK shared config parser: lines split on "\n", comments
// start with "#" or ";", keys are separated from values by "=" or ":" and are
// case-insensitive, and the last assignment of a key in a section wins.
// Indented lines (sub-properties and continuations) and non-profile sections
// (for example "services" or "sso-session") are rejected.
func validateAWSCredential(data []byte, bslConfig map[string]string) error {
	sections := map[string]map[string]string{}
	currentSection := emptyString
	for i, rawLine := range strings.Split(string(data), "\n") {
		lineNumber := i + 1
		line := strings.TrimSuffix(rawLine, "\r")

		if strings.TrimSpace(line) == emptyString {
			continue
		}
		trimmedLeft := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(trimmedLeft, iniCommentHash) || strings.HasPrefix(trimmedLeft, ";") {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' {
			return invalidCredential("aws credential line %d: indented lines are not allowed", lineNumber)
		}

		if section, ok := awsProfileSection(line); ok {
			name, err := awsProfileSectionName(section)
			if err != nil {
				return invalidCredential("aws credential line %d: %s", lineNumber, err)
			}
			currentSection = name
			if _, exists := sections[name]; !exists {
				sections[name] = map[string]string{}
			}
			continue
		}

		key, value, ok := awsProperty(line)
		if !ok {
			return invalidCredential("aws credential line %d: unrecognized content", lineNumber)
		}
		if _, allowed := allowedAWSCredentialKeys[key]; !allowed {
			return invalidCredential("aws credential line %d: key %q is not allowed; allowed keys are %s",
				lineNumber, key, sortedKeys(allowedAWSCredentialKeys))
		}
		// The AWS SDK ignores properties outside of a section.
		if currentSection != emptyString {
			sections[currentSection][key] = value
		}
	}

	profile := bslConfig[awsProfileConfig]
	if profile == emptyString {
		profile = awsDefaultProfile
	}
	if awsProfileValue(sections, profile, awsAccessKeyIDKey) == emptyString ||
		awsProfileValue(sections, profile, awsSecretAccessKeyKey) == emptyString {
		return invalidCredential("aws credential profile %q must set %s and %s",
			profile, awsAccessKeyIDKey, awsSecretAccessKeyKey)
	}
	return nil
}

// awsProfileValue returns the value of key for profile. The file is loaded both
// as a shared credentials file, where the profile section is "[name]", and as a
// shared config file, where it is "[profile name]"; the credentials file wins.
func awsProfileValue(sections map[string]map[string]string, profile, key string) string {
	if value, found := sections[profile][key]; found {
		return value
	}
	return sections["profile "+profile][key]
}

// awsProfileSection returns the content between the brackets of a section
// header line, using the same comment handling as the AWS SDK.
func awsProfileSection(line string) (string, bool) {
	header, _, _ := strings.Cut(line, iniCommentHash)
	header, _, _ = strings.Cut(header, ";")
	header = strings.TrimSpace(header)
	if len(header) < minimumSectionHeaderLength || header[0] != '[' || header[len(header)-1] != ']' {
		return emptyString, false
	}
	return strings.TrimSpace(header[1 : len(header)-1]), true
}

// awsProfileSectionName allows "[default]", "[name]" and "[profile name]" and
// returns the section name the AWS SDK uses for them.
func awsProfileSectionName(section string) (string, error) {
	fields := strings.FieldsFunc(section, func(r rune) bool { return r == ' ' || r == '\t' })
	switch {
	case len(fields) == 1:
		return fields[0], nil
	case len(fields) == profileSectionFieldCount && fields[0] == "profile":
		return "profile " + fields[1], nil
	default:
		return emptyString, fmt.Errorf("section [%s] is not allowed; only profile sections are supported", section)
	}
}

// awsProperty extracts the key and value of a property line the same way the
// AWS SDK does, returning the key in lower case.
func awsProperty(line string) (key, value string, ok bool) {
	trimmed := line
	for _, marker := range []string{" #", " ;", "\t#", "\t;"} {
		trimmed, _, _ = strings.Cut(trimmed, marker)
	}
	trimmed = strings.TrimRight(trimmed, " \t")

	separator := keyValueSeparatorEquals
	equalsIndex := strings.Index(trimmed, keyValueSeparatorEquals)
	colonIndex := strings.Index(trimmed, keyValueSeparatorColon)
	if equalsIndex == -1 || (colonIndex != -1 && colonIndex < equalsIndex) {
		separator = keyValueSeparatorColon
	}
	rawKey, rawValue, found := strings.Cut(trimmed, separator)
	rawKey = strings.TrimSpace(rawKey)
	if !found || rawKey == emptyString {
		return emptyString, emptyString, false
	}
	return strings.ToLower(rawKey), unquoteAWSValue(strings.TrimSpace(rawValue)), true
}

// unquoteAWSValue removes one pair of matching outer quotes, like the AWS SDK.
func unquoteAWSValue(value string) string {
	if len(value) >= minimumQuotedValueLength &&
		((value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'')) {
		return value[1 : len(value)-1]
	}
	return value
}

// validateAzureCredential accepts a Velero Azure credential file containing
// only known static credential entries, plus the entry named by the
// storageAccountKeyEnvVar BSL config, if set. It also requires static
// authentication material: either the storage account key named by
// storageAccountKeyEnvVar, or a complete service principal. Without one of
// them Velero falls back to workload or managed identity, which is the pod's
// own cloud identity.
//
// It follows Velero's dotenv parser: lines are trimmed, "#" starts a comment
// outside quotes, an optional "export " prefix is ignored, keys are separated
// from values by "=" or ":" and the last assignment of a key wins.
func validateAzureCredential(data []byte, bslConfig map[string]string) error {
	allowed := make(map[string]struct{}, len(allowedAzureCredentialKeys)+1)
	for key := range allowedAzureCredentialKeys {
		allowed[key] = struct{}{}
	}
	storageAccountKeyName := bslConfig[azureStorageAccountKeyEnvVarConfig]
	if storageAccountKeyName != emptyString {
		if _, denied := deniedAzureCredentialKeys[storageAccountKeyName]; denied {
			return invalidCredential("spec.config.%s can not be %q", azureStorageAccountKeyEnvVarConfig, storageAccountKeyName)
		}
		allowed[storageAccountKeyName] = struct{}{}
	}

	values := map[string]string{}

	scanner := bufio.NewScanner(bytes.NewReader(data))
	lineNumber := 0
	for scanner.Scan() {
		lineNumber++
		line := strings.TrimSpace(scanner.Text())
		if line == emptyString || strings.HasPrefix(line, iniCommentHash) {
			continue
		}
		key, value, ok := dotenvKeyValue(stripDotenvInlineComment(line))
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
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return invalidCredential("azure credential could not be read: %v", err)
	}

	hasStorageAccountKey := storageAccountKeyName != emptyString && values[storageAccountKeyName] != emptyString
	hasServicePrincipal := values[azureTenantIDKey] != emptyString && values[azureClientIDKey] != emptyString &&
		(values[azureClientSecretKey] != emptyString || values[azureClientCertificateKey] != emptyString)
	if !hasStorageAccountKey && !hasServicePrincipal {
		return invalidCredential("azure credential must set the storage account key named by spec.config.%s, "+
			"or %s, %s and either %s or %s",
			azureStorageAccountKeyEnvVarConfig, azureTenantIDKey, azureClientIDKey, azureClientSecretKey, azureClientCertificateKey)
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

// dotenvKeyValue extracts the key and value of a dotenv line the same way
// Velero's dotenv parser does.
func dotenvKeyValue(line string) (key, value string, ok bool) {
	if strings.HasPrefix(line, "export ") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
	}
	separator := strings.Index(line, keyValueSeparatorEquals)
	colon := strings.Index(line, keyValueSeparatorColon)
	if separator == -1 || (colon != -1 && colon < separator) {
		separator = colon
	}
	if separator == -1 {
		return emptyString, emptyString, false
	}
	key = strings.TrimSpace(line[:separator])
	if key == emptyString {
		return emptyString, emptyString, false
	}
	return key, dotenvValue(strings.TrimSpace(line[separator+1:])), true
}

// dotenvValue unquotes a dotenv value the same way Velero's dotenv parser does.
func dotenvValue(value string) string {
	if len(value) >= minimumQuotedValueLength {
		if strings.HasPrefix(value, doubleQuote) && strings.HasSuffix(value, doubleQuote) {
			unquoted := strings.TrimSuffix(strings.TrimPrefix(value, doubleQuote), doubleQuote)
			unquoted = strings.ReplaceAll(unquoted, `\n`, "\n")
			unquoted = strings.ReplaceAll(unquoted, `\r`, "\r")
			unquoted = strings.ReplaceAll(unquoted, `\\`, `\`)
			unquoted = strings.ReplaceAll(unquoted, `\"`, `"`)
			return unquoted
		}
		if strings.HasPrefix(value, singleQuote) && strings.HasSuffix(value, singleQuote) {
			return strings.TrimSuffix(strings.TrimPrefix(value, singleQuote), singleQuote)
		}
	}
	return value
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
