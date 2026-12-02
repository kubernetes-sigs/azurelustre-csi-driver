/*
Copyright 2019 The Kubernetes Authors.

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

package azurelustre

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storagecache/armstoragecache/v4/fake"
	"github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	mount "k8s.io/mount-utils"
	"sigs.k8s.io/azurelustre-csi-driver/pkg/util"
	azureconfig "sigs.k8s.io/cloud-provider-azure/pkg/provider/config"
)

var DefaultLocationSkuValues = map[string]*LustreSkuValue{
	"AMLFS-Durable-Premium-40":  {IncrementInTib: 96, MaximumInTib: 1536, AvailableZones: []string{"zone1", "zone2", "zone3"}},
	"AMLFS-Durable-Premium-125": {IncrementInTib: 32, MaximumInTib: 256, AvailableZones: []string{"zone1", "zone2", "zone3"}},
	"AMLFS-Durable-Premium-250": {IncrementInTib: 16, MaximumInTib: 256, AvailableZones: []string{"zone1", "zone2", "zone3"}},
	"AMLFS-Durable-Premium-500": {IncrementInTib: 8, MaximumInTib: 256, AvailableZones: []string{"zone1", "zone2", "zone3"}},
}

const (
	fakeNodeID                = "fakeNodeID"
	fakeDriverName            = "fake"
	vendorVersion             = "v0.0.0"
	clusterRequestFailureName = "testShouldFail"
	driverDefaultLocation     = "defaultFakeLocation"
	emptyZonesLocation        = "emptyZonesLocation"
)

func NewFakeDriver(t *testing.T) *Driver {
	t.Helper()
	t.Setenv(DefaultAzureConfigFileEnv, filepath.Join(t.TempDir(), "missing-azure.json"))
	driverOptions := DriverOptions{
		NodeID:                       fakeNodeID,
		DriverName:                   fakeDriverName,
		EnableAzureLustreMockMount:   false,
		EnableAzureLustreMockDynProv: true,
	}
	driver, err := NewDriver(t.Context(), &driverOptions)
	require.NoError(t, err)
	driver.Version = vendorVersion
	driver.cloud = &azureconfig.Config{}
	driver.cloud.SubscriptionID = "defaultFakeSubID"
	driver.location = driverDefaultLocation
	driver.resourceGroup = "defaultFakeResourceGroup"
	driver.dynamicProvisioner = &FakeDynamicProvisioner{}
	driver.pingChecker = &fakePingChecker{}

	return driver
}

func writeFakeCloudConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "azure.json")
	content := `{
    "tenantId": "fake-tenant-id",
    "subscriptionId": "fake-subscription-id",
    "aadClientId": "fake-client-id",
    "aadClientSecret": "fake-client-secret",
    "resourceGroup": "fake-resource-group",
    "location": "fake-location"
}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func newFakeCloudConfig() *azureconfig.Config {
	config := &azureconfig.Config{
		ResourceGroup:     "rg",
		Location:          "westus",
		VnetResourceGroup: "rg",
		VnetName:          "vnet",
		SubnetName:        "subnet",
	}
	config.SubscriptionID = "subscription"
	config.TenantID = "TenantID"
	return config
}

type FakeCommandRunner struct {
	CalledCommands []string
	cmdShouldFail  bool
}

func NewFakeCommandRunner(shouldFail bool) *FakeCommandRunner {
	return &FakeCommandRunner{
		CalledCommands: []string{},
		cmdShouldFail:  shouldFail,
	}
}

func (f *FakeCommandRunner) RunWithTimeout(_ context.Context, _ time.Duration, cmd string, args ...string) (string, error) {
	f.CalledCommands = append(f.CalledCommands, fmt.Sprintf("%s %s", cmd, strings.Join(args, " ")))
	if f.cmdShouldFail {
		return "", errors.New("error occurred calling command: " + cmd)
	}
	return "fake command output", nil
}

type fakePingChecker struct {
	err     error
	onCheck func(string)
}

func (f *fakePingChecker) EnsureReachable(address string) error {
	if f.onCheck != nil {
		f.onCheck(address)
	}
	return f.err
}

type FakeDynamicProvisioner struct {
	DynamicProvisionerInterface
	Filesystems   []*AmlFilesystemProperties
	fakeCallCount map[string]int
	mutex         sync.Mutex
	skuError      error
}

func (f *FakeDynamicProvisioner) recordFakeCall(name string) {
	if f.fakeCallCount == nil {
		f.fakeCallCount = make(map[string]int)
	}
	f.fakeCallCount[name]++
}

func (f *FakeDynamicProvisioner) GetAmlFilesystem(_ context.Context, _ *AmlFilesystemProperties) (*AmlFilesystemResult, error) {
	return nil, nil
}

func (f *FakeDynamicProvisioner) ValidateSubnetCapacity(context.Context, *AmlFilesystemProperties) error {
	return nil
}

func (f *FakeDynamicProvisioner) CreateAmlFilesystem(_ context.Context, amlFilesystemProperties *AmlFilesystemProperties) (*AmlFilesystemResult, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.recordFakeCall("CreateAmlFilesystem")
	if strings.HasSuffix(amlFilesystemProperties.AmlFilesystemName, clusterRequestFailureName) {
		return nil, status.Errorf(codes.InvalidArgument, "error occurred calling API: %s", clusterRequestFailureName)
	}
	f.Filesystems = append(f.Filesystems, amlFilesystemProperties)
	return &AmlFilesystemResult{MGSAddress: "127.0.0.2", CapacityBytes: int64(amlFilesystemProperties.StorageCapacityTiB * util.TiB)}, nil
}

func (f *FakeDynamicProvisioner) DeleteAmlFilesystem(_ context.Context, resourceGroupName, amlFilesystemName string) error {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.recordFakeCall("DeleteAmlFilesystem")
	if amlFilesystemName == clusterRequestFailureName {
		return status.Errorf(codes.InvalidArgument, "error occurred calling API: %s", clusterRequestFailureName)
	}
	f.Filesystems = slices.DeleteFunc(f.Filesystems, func(filesystem *AmlFilesystemProperties) bool {
		return strings.EqualFold(filesystem.ResourceGroupName, resourceGroupName) &&
			strings.EqualFold(filesystem.AmlFilesystemName, amlFilesystemName)
	})
	return nil
}

func (f *FakeDynamicProvisioner) GetSkuValuesForLocation(_ context.Context, location string) (map[string]*LustreSkuValue, error) {
	f.mutex.Lock()
	defer f.mutex.Unlock()
	f.recordFakeCall("GetSkuValuesForLocation")
	if f.skuError != nil {
		return nil, f.skuError
	}
	if location == driverDefaultLocation {
		return DefaultLocationSkuValues, nil
	}
	if location == emptyZonesLocation {
		return map[string]*LustreSkuValue{
			"AMLFS-Durable-Premium-40":  {IncrementInTib: 48, MaximumInTib: 768, AvailableZones: []string{}},
			"AMLFS-Durable-Premium-125": {IncrementInTib: 16, MaximumInTib: 128, AvailableZones: []string{}},
			"AMLFS-Durable-Premium-250": {IncrementInTib: 8, MaximumInTib: 128, AvailableZones: []string{}},
			"AMLFS-Durable-Premium-500": {IncrementInTib: 4, MaximumInTib: 128, AvailableZones: []string{}},
		}, nil
	}
	return map[string]*LustreSkuValue{
		"AMLFS-Durable-Premium-40":  {IncrementInTib: 48, MaximumInTib: 768, AvailableZones: []string{"zone1", "zone2", "zone3"}},
		"AMLFS-Durable-Premium-125": {IncrementInTib: 16, MaximumInTib: 128, AvailableZones: []string{"zone1", "zone2", "zone3"}},
		"AMLFS-Durable-Premium-250": {IncrementInTib: 8, MaximumInTib: 128, AvailableZones: []string{"zone1", "zone2", "zone3"}},
		"AMLFS-Durable-Premium-500": {IncrementInTib: 4, MaximumInTib: 128, AvailableZones: []string{"zone1", "zone2", "zone3"}},
	}, nil
}

func TestAzureConfigFilePath(t *testing.T) {
	for _, test := range []struct {
		name         string
		value        string
		unset        bool
		expectedPath string
	}{
		{name: "unset uses default", unset: true, expectedPath: DefaultConfigFilePathLinux},
		{name: "empty uses default", value: "", expectedPath: DefaultConfigFilePathLinux},
		{name: "whitespace only uses default", value: " \t\n ", expectedPath: DefaultConfigFilePathLinux},
		{name: "explicit path is selected", value: "/test/custom-azure.json", expectedPath: "/test/custom-azure.json"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(DefaultAzureConfigFileEnv, test.value)
			if test.unset {
				require.NoError(t, os.Unsetenv(DefaultAzureConfigFileEnv))
			}

			assert.Equal(t, test.expectedPath, azureConfigFilePath())
		})
	}
}

type blockingDynamicProvisioner struct {
	*FakeDynamicProvisioner
	operation      string
	entered        chan struct{}
	release        chan struct{}
	firstCall      sync.Once
	firstCallError error
}

func newBlockingDynamicProvisioner(operation string) *blockingDynamicProvisioner {
	return &blockingDynamicProvisioner{
		FakeDynamicProvisioner: &FakeDynamicProvisioner{},
		operation:              operation,
		entered:                make(chan struct{}),
		release:                make(chan struct{}),
	}
}

func (provisioner *blockingDynamicProvisioner) CreateAmlFilesystem(ctx context.Context, properties *AmlFilesystemProperties) (*AmlFilesystemResult, error) {
	if err := provisioner.wait(ctx, "create"); err != nil {
		return nil, err
	}
	return provisioner.FakeDynamicProvisioner.CreateAmlFilesystem(ctx, properties)
}

func (provisioner *blockingDynamicProvisioner) DeleteAmlFilesystem(ctx context.Context, resourceGroup, filesystemName string) error {
	if err := provisioner.wait(ctx, "delete"); err != nil {
		return err
	}
	return provisioner.FakeDynamicProvisioner.DeleteAmlFilesystem(ctx, resourceGroup, filesystemName)
}

func (provisioner *blockingDynamicProvisioner) wait(ctx context.Context, operation string) error {
	if operation != provisioner.operation {
		return nil
	}

	// Pause only the first matching call and signal the test to start its competitor.
	// Later calls must proceed normally so the fake cannot hide a missing controller lock.
	firstCall := false
	provisioner.firstCall.Do(func() {
		firstCall = true
		close(provisioner.entered)
	})
	if !firstCall {
		return nil
	}

	// Wait outside Once.Do; blocking inside it would serialize competing calls.
	select {
	case <-provisioner.release:
		return provisioner.firstCallError
	case <-ctx.Done():
		return convertHTTPResponseErrorToGrpcCodeError(ctx.Err())
	}
}

func TestNewDriver(t *testing.T) {
	t.Setenv(DefaultAzureConfigFileEnv, writeFakeCloudConfig(t))

	driverOptions := DriverOptions{
		NodeID:                       fakeNodeID,
		DriverName:                   fakeDriverName,
		EnableAzureLustreMockMount:   false,
		EnableAzureLustreMockDynProv: true,
		WorkingMountDir:              "/tmp",
		RemoveNotReadyTaint:          true,
		AllowUnadvertisedZones:       true,
	}
	d, err := NewDriver(t.Context(), &driverOptions)
	require.NoError(t, err)
	assert.NotNil(t, d)
	assert.NotNil(t, d.cloud)
	assert.Equal(t, nodePod, d.podRole)
	assert.Nil(t, d.dynamicProvisioner, "node pods must not build Azure clients")
	assert.Equal(t, "fake-resource-group", d.resourceGroup)
	assert.Equal(t, "fake-location", d.location)
	assert.Equal(t, fakeNodeID, d.NodeID)
	assert.Equal(t, fakeDriverName, d.Name)
	assert.Equal(t, "fake-subscription-id", d.cloud.SubscriptionID)
	assert.Equal(t, "fake-tenant-id", d.cloud.TenantID)
	assert.Equal(t, "fake-client-id", d.cloud.AADClientID)
	assert.Equal(t, "fake-client-secret", d.cloud.AADClientSecret)
	assert.Equal(t, "fake-location", d.cloud.Location)
	assert.Equal(t, "fake-resource-group", d.cloud.ResourceGroup)
	assert.Equal(t, "/tmp", d.workingMountDir)
	assert.True(t, d.enableAzureLustreMockDynProv, "enableAzureLustreMockDynProv should be true")
	assert.False(t, d.enableAzureLustreMockMount, "enableAzureLustreMockMount should be false")
	assert.True(t, d.removeNotReadyTaint, "removeNotReadyTaint should be true")
	assert.True(t, d.allowUnadvertisedZones, "allowUnadvertisedZones should be true")
}

func TestNewDriverCleanupStartupConfiguration(t *testing.T) {
	for _, test := range []struct {
		name, nodeID, wantError string
		statusOnly, missingDir  bool
	}{
		{name: "node", nodeID: fakeNodeID},
		{name: "controller", wantError: "only supported by the node driver"},
		{name: "status controller with node ID", nodeID: fakeNodeID, statusOnly: true, wantError: "only supported by the node driver"},
		{name: "missing startup directory", nodeID: fakeNodeID, missingDir: true, wantError: "no such file or directory"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(DefaultAzureConfigFileEnv, filepath.Join(t.TempDir(), "missing.json"))
			t.Setenv("POD_UID", "00000000-0000-0000-0000-000000000001")
			t.Setenv("LUSTRE_VERSION", "2.17.0")
			t.Setenv("CLIENT_SHA_SUFFIX", "current")
			t.Setenv("NODE_FLAVOR", "jammy")
			dir := t.TempDir()
			if test.missingDir {
				dir = filepath.Join(dir, "missing")
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "driver-ready"), []byte("stale"), 0o600))
			}
			driver, err := NewDriver(t.Context(), &DriverOptions{
				NodeID: test.nodeID, DriverName: fakeDriverName,
				EnableAzureLustreMockDynProv: true, NodeStartupDir: dir,
				StatusControllerOnly: test.statusOnly,
			})
			if test.wantError != "" {
				require.ErrorContains(t, err, test.wantError)
				assert.Nil(t, driver, "invalid startup must not return a usable driver")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, driver.nodeStartup)
			assert.NoFileExists(t, filepath.Join(dir, "driver-ready"), "construction must invalidate predecessor readiness")
			assert.False(t, driver.nodeStartup.isReady())
			driver.nodeFactReadFile = func(string) ([]byte, error) { return []byte("2.17.0_current"), nil }
			driver.mountAdmissionReadFile = func(string) ([]byte, error) { return []byte(testCompatibilityPolicy), nil }
			observation, err := driver.nodeStartup.observeRuntime()
			require.NoError(t, err, "startup must be wired to the driver's live compatibility observer")
			assert.Equal(t, "2.17.0_current", observation.loadedClient)
			assert.NotEmpty(t, observation.policyFingerprint)
		})
	}
}

func TestNewDriverStatusControllerRequiresClusterConfiguration(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")
	driver, err := NewDriver(t.Context(), &DriverOptions{StatusControllerOnly: true})
	require.ErrorIs(t, err, rest.ErrNotInCluster)
	require.ErrorContains(t, err, "get status-controller in-cluster config")
	assert.Nil(t, driver)
}

type azureTestTransportFunc func(*http.Request) (*http.Response, error)

func (f azureTestTransportFunc) Do(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestNewDriverIdentityModes(t *testing.T) {
	const (
		tenantID  = "00000000-0000-0000-0000-000000000002"
		authority = "https://login.microsoftonline.com"
		issuer    = authority + "/" + tenantID
		audience  = "https://management.core.windows.net/"
		assertion = "synthetic-service-account-token"
		token     = "synthetic-arm-access-token"
	)
	for _, test := range []struct {
		name       string
		credential string
		tokenError string
	}{
		{name: "managed identity", credential: "ManagedIdentityCredential"},
		{name: "workload identity", credential: "WorkloadIdentityCredential"},
		{name: "rejected workload token exchange", credential: "WorkloadIdentityCredential", tokenError: "synthetic assertion rejected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			// A fresh client ID prevents MSAL's process-wide managed identity cache from skipping token acquisition.
			var nonce [6]byte
			_, err := rand.Read(nonce[:])
			require.NoError(t, err)
			clientID := fmt.Sprintf("00000000-0000-4000-8000-%012x", nonce)

			t.Setenv(DefaultAzureConfigFileEnv, writeFakeCloudConfig(t))
			t.Setenv("AZURE_TOKEN_CREDENTIALS", test.credential)
			t.Setenv("AZURE_CLIENT_ID", clientID)
			for _, name := range []string{"IDENTITY_ENDPOINT", "IMDS_ENDPOINT", "MSI_ENDPOINT", "AZURE_POD_IDENTITY_AUTHORITY_HOST", "AZURE_REGIONAL_AUTHORITY_NAME", "KUBERNETES_SERVICE_HOST"} {
				t.Setenv(name, "")
			}
			if test.credential == "WorkloadIdentityCredential" {
				tokenFile := filepath.Join(t.TempDir(), "federated-token")
				require.NoError(t, os.WriteFile(tokenFile, []byte(assertion), 0o600))
				t.Setenv("AZURE_FEDERATED_TOKEN_FILE", tokenFile)
				t.Setenv("AZURE_TENANT_ID", tenantID)
				t.Setenv("AZURE_AUTHORITY_HOST", authority+"/")
			}

			recorder := newMockAmlfsRecorder(nil)
			ready := readyTestAmlFilesystem(expectedAmlFilesystemName)
			ready.Properties.FilesystemSubnet = new("/subscriptions/fake-subscription-id/resourceGroups/fake-resource-group/providers/Microsoft.Network/virtualNetworks/fake-vnet/subnets/fake-subnet-name")
			recorder.recordedAmlfsConfigurations[expectedAmlFilesystemName] = ready
			arm := fake.NewAmlFilesystemsServerTransport(newFakeAmlFilesystemsServer(t, recorder))

			tokenRequested, armRequested := false, false
			transport := azureTestTransportFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "management.azure.com" {
					armRequested = true
				}
				switch req.Method + " " + req.URL.Scheme + "://" + req.URL.Host + req.URL.Path {
				case "GET http://169.254.169.254/metadata/identity/oauth2/token":
					assert.Equal(t, "ManagedIdentityCredential", test.credential)
					assert.Equal(t, "true", req.Header.Get("Metadata"))
					assert.Equal(t, clientID, req.URL.Query().Get("client_id"))
					assert.Equal(t, audience, req.URL.Query().Get("resource"))
					tokenRequested = true
					return identityTestResponse(req, http.StatusOK, `{"access_token":"`+token+`","token_type":"Bearer","expires_in":"3600"}`), nil
				case "GET " + authority + "/common/discovery/instance":
					return identityTestResponse(req, http.StatusOK, `{"tenant_discovery_endpoint":"`+issuer+`/v2.0/.well-known/openid-configuration"}`), nil
				case "GET " + issuer + "/v2.0/.well-known/openid-configuration":
					return identityTestResponse(req, http.StatusOK, `{
						"authorization_endpoint":"`+issuer+`/oauth2/v2.0/authorize",
						"token_endpoint":"`+issuer+`/oauth2/v2.0/token",
						"issuer":"`+issuer+`/v2.0"
					}`), nil
				case "POST " + issuer + "/oauth2/v2.0/token":
					assert.Equal(t, "WorkloadIdentityCredential", test.credential)
					if err := req.ParseForm(); err != nil {
						return nil, fmt.Errorf("decode workload identity token request: %w", err)
					}
					assert.Equal(t, clientID, req.PostForm.Get("client_id"))
					assert.Equal(t, assertion, req.PostForm.Get("client_assertion"))
					assert.Contains(t, strings.Fields(req.PostForm.Get("scope")), audience+"/.default")
					tokenRequested = true
					if test.tokenError != "" {
						return identityTestResponse(req, http.StatusBadRequest, `{"error":"invalid_client","error_description":"`+test.tokenError+`"}`), nil
					}
					return identityTestResponse(req, http.StatusOK, `{"access_token":"`+token+`","token_type":"Bearer","expires_in":3600}`), nil
				case "GET https://management.azure.com" + *ready.ID:
					assert.Equal(t, "Bearer "+token, req.Header.Get("Authorization"))
					return arm.Do(req)
				default:
					return nil, fmt.Errorf("unexpected Azure request: %s %s", req.Method, req.URL)
				}
			})

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			driver, err := newDriver(ctx, &DriverOptions{DriverName: fakeDriverName}, newClusterPingCache, transport)
			require.NoError(t, err)

			request := buildDynamicProvCreateVolumeRequest()
			request.Name = expectedAmlFilesystemName
			request.Parameters = map[string]string{
				VolumeContextSkuName:                 expectedSku,
				VolumeContextVnetName:                expectedVnetName,
				VolumeContextSubnetName:              expectedAmlFilesystemSubnetName,
				VolumeContextMaintenanceDayOfWeek:    "Monday",
				VolumeContextMaintenanceTimeOfDayUtc: "12:00",
			}
			response, err := driver.CreateVolume(ctx, request)

			assert.True(t, tokenRequested, "the first dynamic CreateVolume request must acquire an ARM token")
			if test.tokenError != "" {
				require.ErrorContains(t, err, test.tokenError)
				assert.Equal(t, codes.Unavailable, status.Code(err))
				assert.Nil(t, response)
				assert.False(t, armRequested, "a rejected credential must not reach ARM")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, expectedMgsAddress, response.GetVolume().GetVolumeContext()[VolumeContextMGSIPAddress])
			assert.Equal(t, []string{"AmlFilesystemsServerTransport.Get"}, recorder.fakeCallCount)
		})
	}
}

func identityTestResponse(req *http.Request, code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}
}

func TestNewDriverPreservesCloudConfiguration(t *testing.T) {
	tests := []struct {
		name        string
		config      string
		expectedSub string
		expectedRG  string
	}{
		{
			name: "JSON network subscription and resource group",
			config: `{
    "tenantId": "test-tenant",
    "subscriptionId": "filesystem-sub",
    "networkResourceSubscriptionID": "network-sub",
    "resourceGroup": "filesystem-rg",
    "location": "test-location",
    "vnetResourceGroup": "network-rg",
    "vnetName": "test-vnet",
    "subnetName": "test-subnet"
}`,
			expectedSub: "network-sub",
			expectedRG:  "network-rg",
		},
		{
			name: "YAML subscription and resource group fallbacks",
			config: `tenantId: test-tenant
subscriptionId: filesystem-sub
resourceGroup: filesystem-rg
location: test-location
vnetName: test-vnet
subnetName: test-subnet
`,
			expectedSub: "filesystem-sub",
			expectedRG:  "filesystem-rg",
		},
		{
			name: "unrelated cloud-controller settings do not discard driver configuration",
			config: `{
    "tenantId": "test-tenant",
    "subscriptionId": "filesystem-sub",
    "resourceGroup": "filesystem-rg",
    "location": "test-location",
    "vnetName": "test-vnet",
    "subnetName": "test-subnet",
    "vmType": "standard",
    "disableAvailabilitySetNodes": true
}`,
			expectedSub: "filesystem-sub",
			expectedRG:  "filesystem-rg",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "azure.json")
			require.NoError(t, os.WriteFile(path, []byte(test.config), 0o600))
			t.Setenv(DefaultAzureConfigFileEnv, path)
			t.Setenv("AZURE_TOKEN_CREDENTIALS", "ManagedIdentityCredential")
			t.Setenv("AZURE_CLIENT_ID", "")
			t.Setenv("AZURE_TENANT_ID", "")
			t.Setenv("AZURE_CLIENT_SECRET", "")
			t.Setenv("AZURE_FEDERATED_TOKEN_FILE", "")

			driver, err := NewDriver(t.Context(), &DriverOptions{DriverName: fakeDriverName})
			require.NoError(t, err)
			require.NotNil(t, driver.cloud)
			require.NotNil(t, driver.dynamicProvisioner)
			assert.Equal(t, "filesystem-sub", driver.cloud.SubscriptionID)
			assert.Equal(t, "test-tenant", driver.cloud.TenantID)
			assert.Equal(t, "filesystem-rg", driver.resourceGroup)
			assert.Equal(t, "test-location", driver.location)
			assert.Equal(t, GetUserAgent(fakeDriverName, "", ""), driver.cloud.UserAgent)
			assert.Equal(t, SubnetProperties{
				VnetResourceGroup: test.expectedRG,
				VnetName:          "test-vnet",
				SubnetName:        "test-subnet",
				SubnetID:          fmt.Sprintf(subnetTemplate, test.expectedSub, test.expectedRG, "test-vnet", "test-subnet"),
			}, driver.populateSubnetPropertiesFromCloudConfig(SubnetProperties{}))
		})
	}
}

func TestNewDriverNodeDoesNotResolveARMEndpoint(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		http.Error(w, "node initialization must not query ARM metadata", http.StatusInternalServerError)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "azure.json")
	config := fmt.Sprintf(`{"subscriptionId":"test-subscription","resourceManagerEndpoint":%q}`, server.URL)
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	t.Setenv(DefaultAzureConfigFileEnv, path)
	driver, err := NewDriver(t.Context(), &DriverOptions{NodeID: fakeNodeID, DriverName: fakeDriverName})
	require.NoError(t, err)
	assert.Equal(t, int32(0), requests.Load())
	assert.Nil(t, driver.dynamicProvisioner)
	assert.Equal(t, "test-subscription", driver.cloud.SubscriptionID)
	assert.Equal(t, server.URL, driver.cloud.ResourceManagerEndpoint)
}

func TestGetAzureClientOptionsForClouds(t *testing.T) {
	tests := []struct {
		name     string
		cloud    string
		endpoint string
		audience string
	}{
		{
			name:     "public",
			cloud:    "AzurePublicCloud",
			endpoint: "https://management.azure.com",
			audience: "https://management.core.windows.net/",
		},
		{
			name:     "default when cloud is not provided",
			cloud:    "",
			endpoint: "https://management.azure.com",
			audience: "https://management.core.windows.net/",
		},
		{
			name:     "china",
			cloud:    "AzureChinaCloud",
			endpoint: "https://management.chinacloudapi.cn",
			audience: "https://management.core.chinacloudapi.cn/",
		},
		{
			name:     "government",
			cloud:    "AzureUSGovernmentCloud",
			endpoint: "https://management.usgovcloudapi.net",
			audience: "https://management.core.usgovcloudapi.net/",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := &azureconfig.Config{}
			config.Cloud = test.cloud

			credentialClientOptions, resourceClientOptions, err := getAzureClientOptions(config)
			require.NoError(t, err)

			resourceManager, ok := resourceClientOptions.Cloud.Services[cloud.ResourceManager]
			require.True(t, ok)
			assert.Equal(t, test.endpoint, resourceManager.Endpoint)
			assert.Equal(t, test.audience, resourceManager.Audience)
			assert.Equal(t, resourceClientOptions.Cloud, credentialClientOptions.Cloud)
			assert.Zero(t, credentialClientOptions.Retry.RetryDelay)
			assert.Zero(t, credentialClientOptions.Retry.MaxRetries)
			assert.Nil(t, credentialClientOptions.Transport)
			assert.Empty(t, credentialClientOptions.PerRetryPolicies)
			assert.False(t, credentialClientOptions.InsecureAllowCredentialWithHTTP)
			assert.Zero(t, resourceClientOptions.Retry.RetryDelay)
			assert.Zero(t, resourceClientOptions.Retry.MaxRetries)
			assert.Nil(t, resourceClientOptions.Transport)
			assert.Empty(t, resourceClientOptions.PerRetryPolicies)
			assert.False(t, resourceClientOptions.InsecureAllowCredentialWithHTTP)
		})
	}
}

func TestNewDriverPingCacheError(t *testing.T) {
	t.Setenv(DefaultAzureConfigFileEnv, filepath.Join(t.TempDir(), "missing.json"))
	expectedErr := errors.New("cache initialization failed")
	options := DriverOptions{DriverName: fakeDriverName, EnableAzureLustreMockDynProv: true}
	newPingCache := func(util.CommandRunnerInterface) (*clusterPingCache, error) {
		return nil, expectedErr
	}

	driver, err := newDriver(t.Context(), &options, newPingCache, nil)

	require.ErrorIs(t, err, expectedErr)
	require.ErrorContains(t, err, "failed to initialize ping cache")
	assert.Nil(t, driver, "cache initialization failure must not return a driver")
}

func writeFakeManagedIdentityCloudConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "azure.json")
	content := `{
    "tenantId": "fake-tenant-id",
    "subscriptionId": "fake-subscription-id",
    "resourceGroup": "fake-resource-group",
    "location": "fake-location",
    "useManagedIdentityExtension": true,
    "userAssignedIdentityID": "node-identity-client-id"
}`
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestNewDriverKubeletIdentityFallback(t *testing.T) {
	tests := []struct {
		name             string
		tokenCredentials string
		expectedClientID string
		reason           string
	}{
		{
			name:             "managed identity adopts the node identity",
			tokenCredentials: "ManagedIdentityCredential",
			expectedClientID: "node-identity-client-id",
			reason:           "managed identity must target the node's user-assigned identity, not the system-assigned one",
		},
		{
			name:             "workload identity does not adopt the node identity",
			tokenCredentials: "WorkloadIdentityCredential",
			expectedClientID: "",
			reason:           "the node identity must not stand in for the workload identity the webhook injects",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv(DefaultAzureConfigFileEnv, writeFakeManagedIdentityCloudConfig(t))
			t.Setenv("AZURE_TOKEN_CREDENTIALS", test.tokenCredentials)
			t.Setenv("AZURE_CLIENT_ID", "")
			t.Setenv("AZURE_TENANT_ID", "")
			t.Setenv("AZURE_FEDERATED_TOKEN_FILE", "")
			t.Setenv("AZURE_CLIENT_SECRET", "")

			driverOptions := DriverOptions{
				DriverName:                   fakeDriverName,
				EnableAzureLustreMockDynProv: true,
			}
			_, err := NewDriver(t.Context(), &driverOptions)

			require.NoError(t, err)
			assert.Equal(t, test.expectedClientID, os.Getenv("AZURE_CLIENT_ID"), test.reason)
		})
	}
}

func TestControllerRPCsRejectedWithoutDynamicProvisioner(t *testing.T) {
	t.Setenv(DefaultAzureConfigFileEnv, writeFakeCloudConfig(t))

	driverOptions := DriverOptions{
		NodeID:     fakeNodeID,
		DriverName: fakeDriverName,
	}
	d, err := NewDriver(t.Context(), &driverOptions)
	require.NoError(t, err)
	require.Nil(t, d.dynamicProvisioner, "node pods must not build Azure clients")

	_, createErr := d.CreateVolume(t.Context(), &csi.CreateVolumeRequest{})
	_, deleteErr := d.DeleteVolume(t.Context(), &csi.DeleteVolumeRequest{})

	assert.Equal(t, codes.FailedPrecondition, status.Code(createErr))
	assert.Equal(t, codes.FailedPrecondition, status.Code(deleteErr))
}

func TestNewDriverInvalidConfigFileLocation(t *testing.T) {
	fakeConfigFile := "fake-cred-file.json"

	if err := os.Remove(fakeConfigFile); err != nil && !os.IsNotExist(err) {
		t.Error(err)
	}

	t.Setenv(DefaultAzureConfigFileEnv, fakeConfigFile)

	driverOptions := DriverOptions{
		NodeID:                       fakeNodeID,
		DriverName:                   fakeDriverName,
		EnableAzureLustreMockMount:   false,
		EnableAzureLustreMockDynProv: true,
		WorkingMountDir:              "/tmp",
		RemoveNotReadyTaint:          true,
	}
	d, err := NewDriver(t.Context(), &driverOptions)
	require.NoError(t, err)
	assert.NotNil(t, d)
	assert.Equal(t, &azureconfig.Config{}, d.cloud)
	assert.Equal(t, &DynamicProvisioner{}, d.dynamicProvisioner)
}

func TestNewDriverInvalidConfigFileContents(t *testing.T) {
	invalidConfigFile := "fake-cred-file.json"
	invalidConfigContent := `;;;....invalid########`

	if err := os.WriteFile(invalidConfigFile, []byte(invalidConfigContent), 0o600); err != nil {
		t.Error(err)
	}

	defer func() {
		if err := os.Remove(invalidConfigFile); err != nil {
			t.Error(err)
		}
	}()

	t.Setenv(DefaultAzureConfigFileEnv, invalidConfigFile)

	driverOptions := DriverOptions{
		NodeID:                       fakeNodeID,
		DriverName:                   fakeDriverName,
		EnableAzureLustreMockMount:   false,
		EnableAzureLustreMockDynProv: true,
		WorkingMountDir:              "/tmp",
		RemoveNotReadyTaint:          true,
	}
	d, err := NewDriver(t.Context(), &driverOptions)
	require.NoError(t, err)
	assert.NotNil(t, d)
	assert.Equal(t, &azureconfig.Config{}, d.cloud)
	assert.Equal(t, &DynamicProvisioner{}, d.dynamicProvisioner)
}

func TestNewDriverNoCloudConfigReturnsError(t *testing.T) {
	missingConfigFile := "fake-cred-file-no-config.json"

	if err := os.Remove(missingConfigFile); err != nil && !os.IsNotExist(err) {
		t.Error(err)
	}

	t.Setenv(DefaultAzureConfigFileEnv, missingConfigFile)

	driverOptions := DriverOptions{
		NodeID:                       fakeNodeID,
		DriverName:                   fakeDriverName,
		EnableAzureLustreMockMount:   false,
		EnableAzureLustreMockDynProv: false,
		WorkingMountDir:              "/tmp",
		RemoveNotReadyTaint:          true,
	}
	d, err := NewDriver(t.Context(), &driverOptions)
	require.Error(t, err, "NewDriver should return an error when no cloud config is provided and mock dynamic provisioning is disabled")
	assert.Nil(t, d, "driver should be nil when NewDriver fails")
}

func TestSelectForceUnmounter(t *testing.T) {
	t.Run("returns force unmounter when the mounter supports it", func(t *testing.T) {
		forceUnmounter, err := selectForceUnmounter(&fakeMounter{})
		require.NoError(t, err)
		assert.NotNil(t, forceUnmounter, "force unmounter should be returned when the mounter supports it")
	})

	t.Run("returns an error when the mounter does not support force unmount", func(t *testing.T) {
		forceUnmounter, err := selectForceUnmounter(&mount.FakeMounter{})
		require.Error(t, err, "an error should be returned when the mounter does not support force unmount")
		assert.Nil(t, forceUnmounter, "force unmounter should be nil when not supported")
	})
}

func TestIsCorruptedDir(t *testing.T) {
	existingMountPath := t.TempDir()

	tests := []struct {
		desc           string
		dir            string
		expectedResult bool
	}{
		{
			desc:           "NotExist dir",
			dir:            filepath.Join(existingMountPath, "missing"),
			expectedResult: false,
		},
		{
			desc:           "Existing dir",
			dir:            existingMountPath,
			expectedResult: false,
		},
	}

	for i, test := range tests {
		isCorruptedDir := IsCorruptedDir(test.dir)
		assert.Equal(t, test.expectedResult, isCorruptedDir, "TestCase[%d]: %s", i, test.desc)
	}
}

func TestGetLustreVolFromID(t *testing.T) {
	cases := []struct {
		desc                 string
		volumeID             string
		expectedLustreVolume *lustreVolume
		expectedErr          error
	}{
		{
			desc:     "correct old volume id",
			volumeID: "vol_1#lustrefs#1.1.1.1",
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#lustrefs#1.1.1.1",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "",
			},
		},
		{
			desc:     "correct simple volume id",
			volumeID: "vol_1#lustrefs#1.1.1.1##",
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#lustrefs#1.1.1.1##",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "",
			},
		},
		{
			desc:     "correct volume id",
			volumeID: "vol_1#lustrefs#1.1.1.1#testSubDir#t#testAmlfsRg",
			expectedLustreVolume: &lustreVolume{
				id:                           "vol_1#lustrefs#1.1.1.1#testSubDir#t#testAmlfsRg",
				name:                         "vol_1",
				azureLustreName:              "lustrefs",
				mgsIPAddress:                 "1.1.1.1",
				subDir:                       "testSubDir",
				createdByDynamicProvisioning: true,
				resourceGroupName:            "testAmlfsRg",
			},
		},
		{
			desc:     "correct volume id with extra slashes",
			volumeID: "vol_1#lustrefs/#1.1.1.1#/testSubDir/",
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#lustrefs/#1.1.1.1#/testSubDir/",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "testSubDir",
			},
		},
		{
			desc:     "correct volume id with empty sub-dir",
			volumeID: "vol_1#lustrefs#1.1.1.1##",
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#lustrefs#1.1.1.1##",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "",
			},
		},
		{
			desc:     "correct volume id with empty sub-dir, old format",
			volumeID: "vol_1#lustrefs#1.1.1.1#",
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#lustrefs#1.1.1.1#",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "",
			},
		},
		{
			desc:     "correct volume id with filesystem rg but empty sub-dir",
			volumeID: "vol_1#lustrefs#1.1.1.1##t#testAmlfsRg",
			expectedLustreVolume: &lustreVolume{
				id:                           "vol_1#lustrefs#1.1.1.1##t#testAmlfsRg",
				name:                         "vol_1",
				azureLustreName:              "lustrefs",
				mgsIPAddress:                 "1.1.1.1",
				subDir:                       "",
				createdByDynamicProvisioning: true,
				resourceGroupName:            "testAmlfsRg",
			},
		},
		{
			desc:     "correct volume id with multiple sub-dir levels",
			volumeID: "vol_1#lustrefs#1.1.1.1#testSubDir/nestedSubDir",
			expectedLustreVolume: &lustreVolume{
				id:              "vol_1#lustrefs#1.1.1.1#testSubDir/nestedSubDir",
				name:            "vol_1",
				azureLustreName: "lustrefs",
				mgsIPAddress:    "1.1.1.1",
				subDir:          "testSubDir/nestedSubDir",
			},
		},
		{
			desc:                 "incorrect volume id",
			volumeID:             "vol_1",
			expectedLustreVolume: nil,
			expectedErr:          errors.New("could not split volume ID \"vol_1\" into lustre name and ip address"),
		},
	}
	for _, test := range cases {
		t.Run(test.desc, func(t *testing.T) {
			lustreVolume, err := getLustreVolFromID(test.volumeID)

			if test.expectedErr == nil {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, test.expectedErr.Error())
			}
			assert.Equal(t, test.expectedLustreVolume, lustreVolume, "Desc: %s - Incorrect lustre volume: %v - Expected: %v", test.desc, lustreVolume, test.expectedLustreVolume)
		})
	}
}

func TestPopulateSubnetPropertiesFromCloudConfig(t *testing.T) {
	testCases := []struct {
		name                          string
		subscriptionID                string
		networkResourceSubscriptionID string
		resourceGroup                 string
		vnetResourceGroup             string
		input                         SubnetProperties
		expected                      SubnetProperties
	}{
		{
			name:              "NetworkResourceSubscriptionID is Empty",
			subscriptionID:    "fakeSubID",
			resourceGroup:     "foo",
			vnetResourceGroup: "foo",
			expected: SubnetProperties{
				VnetResourceGroup: "foo",
				SubnetID:          fmt.Sprintf(subnetTemplate, "fakeSubID", "foo", "", ""),
			},
		},
		{
			name:                          "NetworkResourceSubscriptionID is not Empty",
			subscriptionID:                "fakeSubID",
			networkResourceSubscriptionID: "fakeNetSubID",
			resourceGroup:                 "foo",
			vnetResourceGroup:             "foo",
			expected: SubnetProperties{
				VnetResourceGroup: "foo",
				SubnetID:          fmt.Sprintf(subnetTemplate, "fakeNetSubID", "foo", "", ""),
			},
		},
		{
			name:                          "VnetResourceGroup is Empty",
			subscriptionID:                "bar",
			networkResourceSubscriptionID: "bar",
			resourceGroup:                 "fakeResourceGroup",
			expected: SubnetProperties{
				VnetResourceGroup: "fakeResourceGroup",
				SubnetID:          fmt.Sprintf(subnetTemplate, "bar", "fakeResourceGroup", "", ""),
			},
		},
		{
			name:                          "VnetResourceGroup is not Empty",
			subscriptionID:                "bar",
			networkResourceSubscriptionID: "bar",
			resourceGroup:                 "fakeResourceGroup",
			vnetResourceGroup:             "fakeVnetResourceGroup",
			expected: SubnetProperties{
				VnetResourceGroup: "fakeVnetResourceGroup",
				SubnetID:          fmt.Sprintf(subnetTemplate, "bar", "fakeVnetResourceGroup", "", ""),
			},
		},
		{
			name:                          "VnetResourceGroup, vnetName, subnetName is specified",
			subscriptionID:                "bar",
			networkResourceSubscriptionID: "bar",
			resourceGroup:                 "fakeResourceGroup",
			vnetResourceGroup:             "fakeVnetResourceGroup",
			input: SubnetProperties{
				VnetResourceGroup: "vnetrg",
				VnetName:          "vnetName",
				SubnetName:        "subnetName",
			},
			expected: SubnetProperties{
				VnetResourceGroup: "vnetrg",
				VnetName:          "vnetName",
				SubnetName:        "subnetName",
				SubnetID:          fmt.Sprintf(subnetTemplate, "bar", "vnetrg", "vnetName", "subnetName"),
			},
		},
	}
	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			driver := NewFakeDriver(t)
			driver.cloud = &azureconfig.Config{}
			driver.cloud.SubscriptionID = testCase.subscriptionID
			driver.cloud.NetworkResourceSubscriptionID = testCase.networkResourceSubscriptionID
			driver.cloud.ResourceGroup = testCase.resourceGroup
			driver.cloud.VnetResourceGroup = testCase.vnetResourceGroup

			actual := driver.populateSubnetPropertiesFromCloudConfig(testCase.input)

			assert.Equal(t, testCase.expected, actual)
		})
	}
}

func TestRemoveNotReadyTaintIfNeeded(t *testing.T) {
	expectedNotReadyTaint := fakeDriverName + AgentNotReadyNodeTaintKeySuffix
	testCases := []struct {
		name           string
		nodeName       string
		nodeExists     bool
		featureEnabled bool
		expectedPatch  bool
		initialTaints  []corev1.Taint
		expectedError  bool
		expectedTaints []string
	}{
		{
			name:           "Won't remove taint if feature is disabled",
			nodeName:       "test-node",
			nodeExists:     true,
			featureEnabled: false,
			expectedPatch:  false,
			initialTaints: []corev1.Taint{
				{
					Key:    expectedNotReadyTaint,
					Value:  "NotReady",
					Effect: corev1.TaintEffectNoSchedule,
				},
			},
			expectedError:  false,
			expectedTaints: []string{expectedNotReadyTaint},
		},
		{
			name:           "Other taints are ignored",
			nodeName:       "test-node",
			nodeExists:     true,
			featureEnabled: true,
			expectedPatch:  false,
			initialTaints: []corev1.Taint{
				{
					Key:    "other-taint",
					Value:  "value",
					Effect: corev1.TaintEffectNoSchedule,
				},
			},
			expectedError:  false,
			expectedTaints: []string{"other-taint"},
		},
		{
			name:           "Removes agent-not-ready taint",
			nodeName:       "test-node",
			nodeExists:     true,
			featureEnabled: true,
			expectedPatch:  true,
			initialTaints: []corev1.Taint{
				{
					Key:    expectedNotReadyTaint,
					Value:  "NotReady",
					Effect: corev1.TaintEffectNoSchedule,
				},
			},
			expectedError:  false,
			expectedTaints: []string{},
		},
		{
			name:           "Leaves other taints when removing agent-not-ready taint",
			nodeName:       "test-node",
			nodeExists:     true,
			featureEnabled: true,
			expectedPatch:  true,
			initialTaints: []corev1.Taint{
				{
					Key:    expectedNotReadyTaint,
					Value:  "NotReady",
					Effect: corev1.TaintEffectNoSchedule,
				},
				{
					Key:    "other-taint",
					Value:  "value",
					Effect: corev1.TaintEffectNoSchedule,
				},
			},
			expectedError:  false,
			expectedTaints: []string{"other-taint"},
		},
		{
			name:           "Handles node with no taints",
			nodeName:       "test-node",
			nodeExists:     true,
			featureEnabled: true,
			expectedPatch:  false,
			initialTaints:  []corev1.Taint{},
			expectedError:  false,
			expectedTaints: []string{},
		},
		{
			name:           "Handles node that doesn't exist",
			nodeName:       "nonexistent-node",
			nodeExists:     false,
			featureEnabled: true,
			expectedPatch:  false,
			initialTaints:  []corev1.Taint{},
			expectedError:  true,
			expectedTaints: []string{},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()

				// Create fake kubernetes client
				fakeClient := kubefake.NewSimpleClientset()

				// Create node if it should exist
				if tc.nodeExists {
					node := &corev1.Node{
						ObjectMeta: metav1.ObjectMeta{
							Name: tc.nodeName,
						},
						Spec: corev1.NodeSpec{
							Taints: tc.initialTaints,
						},
						Status: corev1.NodeStatus{
							Allocatable: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("2"),
								corev1.ResourceMemory: resource.MustParse("4Gi"),
							},
						},
					}
					_, err := fakeClient.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
					require.NoError(t, err)

					// Create CSINode for taint removal function
					csiNode := &storagev1.CSINode{
						ObjectMeta: metav1.ObjectMeta{
							Name: tc.nodeName,
						},
						Spec: storagev1.CSINodeSpec{
							Drivers: []storagev1.CSINodeDriver{
								{
									Name: fakeDriverName,
								},
							},
						},
					}
					_, err = fakeClient.StorageV1().CSINodes().Create(ctx, csiNode, metav1.CreateOptions{})
					require.NoError(t, err)
				}

				// Create driver with fake client
				initialDelay := 1 * time.Second
				d := NewFakeDriver(t)
				d.NodeID = tc.nodeName
				d.kubeClient = fakeClient
				d.removeNotReadyTaint = tc.featureEnabled
				d.taintRemovalInitialDelay = initialDelay
				d.taintRemovalBackoff = wait.Backoff{
					Duration: 500 * time.Millisecond,
					Factor:   2,
					Steps:    10, // Max delay = 0.5 * 2^9 = ~4 minutes
				}
				maxBackoffDelay := time.Duration(float64(d.taintRemovalBackoff.Duration) * math.Pow(d.taintRemovalBackoff.Factor, float64(d.taintRemovalBackoff.Steps)-1))

				start := time.Now()

				d.removeNotReadyTaintIfNeeded()

				// Wait for taint removal to start
				time.Sleep(d.taintRemovalInitialDelay)
				if tc.expectedError {
					// Wait max backoff time to ensure retries are done
					time.Sleep(maxBackoffDelay)
					t.Logf("Max backoff delay %v\n", maxBackoffDelay)
				}
				// Wait for taint removal to finish
				synctest.Wait()
				removalTime := time.Since(start)
				t.Logf("Total taint removal time %v\n", removalTime)

				// Verify taint was removed if expected
				if tc.nodeExists {
					node, err := fakeClient.CoreV1().Nodes().Get(ctx, tc.nodeName, metav1.GetOptions{})
					require.NoError(t, err)

					actualTaints := make([]string, len(node.Spec.Taints))
					for i, taint := range node.Spec.Taints {
						actualTaints[i] = taint.Key
					}
					assert.Equal(t, tc.expectedTaints, actualTaints)
				}

				// Verify expected actions were taken
				actions := fakeClient.Actions()
				var actualActions []string
				for _, action := range actions {
					actualActions = append(actualActions, action.GetVerb())
				}
				if tc.expectedPatch {
					assert.Contains(t, actualActions, "patch")
				} else {
					assert.NotContains(t, actualActions, "patch")
				}
				if tc.expectedError {
					assert.Equal(t, initialDelay+maxBackoffDelay, removalTime, "Taint removal should take max backoff time when errors are expected")
				} else {
					assert.Equal(t, initialDelay, removalTime, "Taint removal should complete before max backoff time when no errors are expected")
				}
			})
		})
	}
}

func TestAddControllerServiceCapabilities(t *testing.T) {
	d := NewFakeDriver(t)
	cl := []csi.ControllerServiceCapability_RPC_Type{csi.ControllerServiceCapability_RPC_UNKNOWN}
	d.AddControllerServiceCapabilities(cl)
	assert.Len(t, d.Cap, 1)
	assert.Equal(t, csi.ControllerServiceCapability_RPC_UNKNOWN, d.Cap[0].GetRpc().GetType())
}

func TestAddNodeServiceCapabilities(t *testing.T) {
	d := NewFakeDriver(t)

	nl := []csi.NodeServiceCapability_RPC_Type{csi.NodeServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER}
	d.AddNodeServiceCapabilities(nl)
	assert.Len(t, d.NSCap, 1)
	assert.Equal(t, csi.NodeServiceCapability_RPC_SINGLE_NODE_MULTI_WRITER, d.NSCap[0].GetRpc().GetType())
}

func TestAddVolumeCapabilityAccessModes(t *testing.T) {
	d := NewFakeDriver(t)

	vc := []csi.VolumeCapability_AccessMode_Mode{csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER}
	d.AddVolumeCapabilityAccessModes(vc)
	assert.Len(t, d.VC, 1)
	assert.Equal(t, csi.VolumeCapability_AccessMode_MULTI_NODE_MULTI_WRITER, d.VC[0].GetMode())
}

func TestAzureIdentityConfigurationMessage(t *testing.T) {
	const (
		clientID  = "test-client-id"
		tenantID  = "test-tenant-id"
		tokenFile = "fake-token-file"
	)

	tests := []struct {
		name             string
		tokenCredentials string
		clientID         string
		federatedToken   string
		tenantID         string
		expected         string
	}{
		{
			name:             "workload identity fully injected",
			tokenCredentials: "WorkloadIdentityCredential",
			clientID:         clientID,
			federatedToken:   tokenFile,
			tenantID:         tenantID,
			expected:         `authenticating with workload identity (client ID "test-client-id")`,
		},
		{
			name:             "workload identity setting is matched case-insensitively",
			tokenCredentials: "workloadidentitycredential",
			clientID:         clientID,
			federatedToken:   tokenFile,
			tenantID:         tenantID,
			expected:         `authenticating with workload identity (client ID "test-client-id")`,
		},
		{
			name:             "workload identity without an injected client ID",
			tokenCredentials: "WorkloadIdentityCredential",
			federatedToken:   tokenFile,
			tenantID:         tenantID,
			expected:         "configured for workload identity but AZURE_CLIENT_ID is not set; token acquisition will fail until the webhook injects it",
		},
		{
			name:             "workload identity without an injected token file",
			tokenCredentials: "WorkloadIdentityCredential",
			clientID:         clientID,
			tenantID:         tenantID,
			expected:         "configured for workload identity but AZURE_FEDERATED_TOKEN_FILE is not set; token acquisition will fail until the webhook injects it",
		},
		{
			name:             "workload identity without an injected tenant ID",
			tokenCredentials: "WorkloadIdentityCredential",
			clientID:         clientID,
			federatedToken:   tokenFile,
			expected:         "configured for workload identity but AZURE_TENANT_ID is not set; token acquisition will fail until the webhook injects it",
		},
		{
			name:             "workload identity with nothing injected names the variable azidentity reports first",
			tokenCredentials: "WorkloadIdentityCredential",
			expected:         "configured for workload identity but AZURE_CLIENT_ID is not set; token acquisition will fail until the webhook injects it",
		},
		{
			name:             "managed identity",
			tokenCredentials: "ManagedIdentityCredential",
			clientID:         clientID,
			expected:         `authenticating with managed identity (client ID "test-client-id")`,
		},
		{
			name:             "managed identity without a client ID uses the system-assigned identity",
			tokenCredentials: "ManagedIdentityCredential",
			expected:         `authenticating with managed identity (client ID "")`,
		},
		{
			name:     "without credential setting uses managed identity",
			clientID: clientID,
			expected: `authenticating with managed identity (client ID "test-client-id")`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("AZURE_TOKEN_CREDENTIALS", test.tokenCredentials)
			t.Setenv("AZURE_CLIENT_ID", test.clientID)
			t.Setenv("AZURE_FEDERATED_TOKEN_FILE", test.federatedToken)
			t.Setenv("AZURE_TENANT_ID", test.tenantID)

			msg := azureIdentityConfigurationMessage()

			assert.Equal(t, test.expected, msg)
		})
	}
}
