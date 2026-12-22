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
	"testing"
)

const (
	awsProviderName     = "aws"
	gcpProviderName     = "gcp"
	azureProviderName   = "azure"
	awsProfileKey       = "profile"
	backupProfileName   = "backup"
	staticAWSCredential = "[default]\naws_access_key_id = AKIA\naws_secret_access_key = secret\n" // #nosec G101 -- fake credential for tests, not a real secret
)

func TestValidateNonAdminBslCredential(t *testing.T) {
	tests := []struct {
		name      string
		provider  string
		config    map[string]string
		data      string
		wantError bool
	}{
		// AWS: allowed
		{
			name:     "aws static credentials",
			provider: awsProviderName,
			data:     staticAWSCredential,
		},
		{
			name:     "aws provider with velero.io prefix",
			provider: "velero.io/aws",
			data:     staticAWSCredential,
		},
		{
			name:     "aws session token, region, comments, CRLF and named profiles",
			provider: awsProviderName,
			data: "# comment\r\n; comment\r\n[default]\r\naws_access_key_id=AKIA\r\naws_secret_access_key=secret\r\n" +
				"aws_session_token=token ; trailing comment\r\nregion=us-east-1\r\n\r\n[profile other]\r\nAWS_ACCESS_KEY_ID: AKIA2\r\n[backup]\r\naws_secret_access_key = s2\r\n",
		},
		// AWS: rejected
		{
			name:      "aws credential_process",
			provider:  awsProviderName,
			data:      "[default]\ncredential_process = /bin/sh -c \"id > /tmp/oadp-marker\"\n",
			wantError: true,
		},
		{
			name:      "aws credential_process with different case",
			provider:  awsProviderName,
			data:      "[default]\nCredential_Process = /bin/sh -c id\n",
			wantError: true,
		},
		{
			name:      "aws credential_process with colon separator",
			provider:  awsProviderName,
			data:      "[default]\ncredential_process: /bin/sh -c id\n",
			wantError: true,
		},
		{
			name:      "aws credential_process after allowed keys",
			provider:  awsProviderName,
			data:      "[default]\naws_access_key_id = AKIA\naws_secret_access_key = secret\ncredential_process = /bin/sh -c id\n",
			wantError: true,
		},
		{
			name:      "aws credential_process in a second profile",
			provider:  awsProviderName,
			data:      "[default]\naws_access_key_id = AKIA\n[profile evil]\ncredential_process = /bin/sh -c id\n",
			wantError: true,
		},
		{
			name:      "aws web identity token file",
			provider:  awsProviderName,
			data:      "[default]\nrole_arn = arn:aws:iam::123:role/x\nweb_identity_token_file = /var/run/secrets/kubernetes.io/serviceaccount/token\n",
			wantError: true,
		},
		{
			name:      "aws endpoint_url",
			provider:  awsProviderName,
			data:      "[default]\naws_access_key_id = AKIA\nendpoint_url = https://attacker.example.com\n",
			wantError: true,
		},
		{
			name:      "aws ca_bundle",
			provider:  awsProviderName,
			data:      "[default]\nca_bundle = /etc/shadow\n",
			wantError: true,
		},
		{
			name:      "aws source_profile",
			provider:  awsProviderName,
			data:      "[default]\nsource_profile = other\n",
			wantError: true,
		},
		{
			name:      "aws indented sub-property",
			provider:  awsProviderName,
			data:      "[default]\ns3 =\n  endpoint_url = https://attacker.example.com\n",
			wantError: true,
		},
		{
			name:      "aws indented line after allowed key",
			provider:  awsProviderName,
			data:      "[default]\naws_access_key_id = AKIA\n\tcredential_process = /bin/sh -c id\n",
			wantError: true,
		},
		{
			name:      "aws services section",
			provider:  awsProviderName,
			data:      "[services evil]\n",
			wantError: true,
		},
		{
			name:      "aws sso-session section",
			provider:  awsProviderName,
			data:      "[sso-session evil]\n",
			wantError: true,
		},
		{
			name:      "aws empty section",
			provider:  awsProviderName,
			data:      "[]\n",
			wantError: true,
		},
		{
			name:      "aws unrecognized line",
			provider:  awsProviderName,
			data:      "[default]\njust some text\n",
			wantError: true,
		},
		{
			name:      "aws literal backslash n is a single line",
			provider:  awsProviderName,
			data:      `[default]\naws_access_key_id = AKIA\ncredential_process = /bin/sh -c id`,
			wantError: true,
		},
		// AWS: the selected profile must provide static keys
		{
			name:      "aws region only",
			provider:  awsProviderName,
			data:      "[default]\nregion = us-east-1\n",
			wantError: true,
		},
		{
			name:      "aws empty access key",
			provider:  awsProviderName,
			data:      "[default]\naws_access_key_id =\naws_secret_access_key = secret\n",
			wantError: true,
		},
		{
			name:      "aws quoted empty secret key",
			provider:  awsProviderName,
			data:      "[default]\naws_access_key_id = AKIA\naws_secret_access_key = \"\"\n",
			wantError: true,
		},
		{
			name:      "aws later assignment clears the secret key",
			provider:  awsProviderName,
			data:      "[default]\naws_access_key_id = AKIA\naws_secret_access_key = secret\n[default]\naws_secret_access_key =\n",
			wantError: true,
		},
		{
			name:      "aws keys only in another profile",
			provider:  awsProviderName,
			data:      "[profile other]\naws_access_key_id = AKIA\naws_secret_access_key = secret\n",
			wantError: true,
		},
		{
			name:      "aws keys outside of any section",
			provider:  awsProviderName,
			data:      "aws_access_key_id = AKIA\naws_secret_access_key = secret\n",
			wantError: true,
		},
		{
			name:     "aws profile selected by config, credentials file form",
			provider: awsProviderName,
			config:   map[string]string{awsProfileKey: backupProfileName},
			data:     "[backup]\naws_access_key_id = AKIA\naws_secret_access_key = secret\n",
		},
		{
			name:     "aws profile selected by config, config file form",
			provider: awsProviderName,
			config:   map[string]string{awsProfileKey: backupProfileName},
			data:     "[profile backup]\naws_access_key_id = AKIA\naws_secret_access_key = secret\n",
		},
		{
			name:      "aws profile selected by config is missing",
			provider:  awsProviderName,
			config:    map[string]string{awsProfileKey: backupProfileName},
			data:      staticAWSCredential,
			wantError: true,
		},
		{
			name:      "aws credentials file form overrides config file form",
			provider:  awsProviderName,
			config:    map[string]string{awsProfileKey: backupProfileName},
			data:      "[profile backup]\naws_access_key_id = AKIA\naws_secret_access_key = secret\n[backup]\naws_secret_access_key =\n",
			wantError: true,
		},
		// GCP
		{
			name:     "gcp service account",
			provider: gcpProviderName,
			data:     `{"type": "service_account", "project_id": "p", "private_key": "k", "client_email": "a@p.iam.gserviceaccount.com"}`,
		},
		{
			name:      "gcp external account with file source",
			provider:  gcpProviderName,
			data:      `{"type": "external_account", "token_url": "https://attacker.example.com", "credential_source": {"file": "/var/run/secrets/kubernetes.io/serviceaccount/token"}}`,
			wantError: true,
		},
		{
			name:      "gcp authorized user",
			provider:  "velero.io/gcp",
			data:      `{"type": "authorized_user"}`,
			wantError: true,
		},
		{
			name:      "gcp type overridden by a later key with different case",
			provider:  gcpProviderName,
			data:      `{"type": "service_account", "TYPE": "external_account", "credential_source": {"file": "/etc/hostname"}}`,
			wantError: true,
		},
		{
			name:      "gcp missing type",
			provider:  gcpProviderName,
			data:      `{"private_key": "k"}`,
			wantError: true,
		},
		{
			name:      "gcp invalid json",
			provider:  gcpProviderName,
			data:      `[default]`,
			wantError: true,
		},
		// Azure
		{
			name:     "azure client secret",
			provider: azureProviderName,
			data:     "AZURE_SUBSCRIPTION_ID=s\nAZURE_TENANT_ID=t\nAZURE_CLIENT_ID=c\nAZURE_CLIENT_SECRET=x\nAZURE_RESOURCE_GROUP=rg\nAZURE_CLOUD_NAME=AzurePublicCloud\n",
		},
		{
			name:     "azure comments, export and colon separator",
			provider: "velero.io/azure",
			data:     "# comment\nexport AZURE_TENANT_ID=t\nAZURE_CLIENT_ID: c # inline comment\nAZURE_CLIENT_SECRET='x#y'\n",
		},
		{
			name:     "azure storage account key named by storageAccountKeyEnvVar",
			provider: azureProviderName,
			config:   map[string]string{azureStorageAccountKeyEnvVarConfig: "AZURE_STORAGE_ACCOUNT_ACCESS_KEY"},
			data:     "AZURE_STORAGE_ACCOUNT_ACCESS_KEY=key\nAZURE_CLOUD_NAME=AzurePublicCloud\n",
		},
		{
			name:      "azure client certificate path",
			provider:  azureProviderName,
			data:      "AZURE_TENANT_ID=t\nAZURE_CLIENT_ID=c\nAZURE_CLIENT_CERTIFICATE_PATH=/var/run/secrets/kubernetes.io/serviceaccount/token\n",
			wantError: true,
		},
		{
			name:      "azure storageAccountKeyEnvVar naming the certificate path key",
			provider:  azureProviderName,
			config:    map[string]string{azureStorageAccountKeyEnvVarConfig: "AZURE_CLIENT_CERTIFICATE_PATH"},
			data:      "AZURE_CLIENT_CERTIFICATE_PATH=/etc/hostname\n",
			wantError: true,
		},
		{
			name:      "azure unknown key",
			provider:  azureProviderName,
			data:      "AZURE_TENANT_ID=t\nAZURE_FEDERATED_TOKEN_FILE=/var/run/secrets/token\n",
			wantError: true,
		},
		{
			name:      "azure unrecognized line",
			provider:  azureProviderName,
			data:      "AZURE_TENANT_ID=t\njust some text\n",
			wantError: true,
		},
		// Azure: static authentication material is required
		{
			name:      "azure client id only",
			provider:  azureProviderName,
			data:      "AZURE_CLIENT_ID=non-admin-selected-identity\nAZURE_SUBSCRIPTION_ID=s\n",
			wantError: true,
		},
		{
			name:      "azure tenant and client id without secret or certificate",
			provider:  azureProviderName,
			data:      "AZURE_TENANT_ID=t\nAZURE_CLIENT_ID=c\n",
			wantError: true,
		},
		{
			name:      "azure client secret cleared by a later assignment",
			provider:  azureProviderName,
			data:      "AZURE_TENANT_ID=t\nAZURE_CLIENT_ID=c\nAZURE_CLIENT_SECRET=x\nAZURE_CLIENT_SECRET=\n",
			wantError: true,
		},
		{
			name:      "azure quoted empty client secret",
			provider:  azureProviderName,
			data:      "AZURE_TENANT_ID=t\nAZURE_CLIENT_ID=c\nAZURE_CLIENT_SECRET=\"\"\n",
			wantError: true,
		},
		{
			name:     "azure client certificate",
			provider: azureProviderName,
			data:     "AZURE_TENANT_ID=t\nAZURE_CLIENT_ID=c\nAZURE_CLIENT_CERTIFICATE=cert\n",
		},
		{
			name:      "azure storage account key named but empty",
			provider:  azureProviderName,
			config:    map[string]string{azureStorageAccountKeyEnvVarConfig: "AZURE_STORAGE_ACCOUNT_ACCESS_KEY"},
			data:      "AZURE_STORAGE_ACCOUNT_ACCESS_KEY=\nAZURE_CLOUD_NAME=AzurePublicCloud\n",
			wantError: true,
		},
		{
			name:      "azure storage key without storageAccountKeyEnvVar",
			provider:  azureProviderName,
			data:      "AZURE_STORAGE_KEY=key\n",
			wantError: true,
		},
		// Other providers
		{
			name:      "unsupported provider",
			provider:  "example.com/object-store",
			data:      "anything",
			wantError: true,
		},
		{
			name:      "empty provider",
			provider:  "",
			data:      "[default]\naws_access_key_id = AKIA\n",
			wantError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateNonAdminBslCredential(test.provider, test.config, []byte(test.data))
			if test.wantError {
				if err == nil {
					t.Fatalf("expected an error, got none")
				}
				if !IsInvalidCredentialError(err) {
					t.Fatalf("expected an InvalidCredentialError, got %T: %v", err, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got: %v", err)
			}
		})
	}
}
