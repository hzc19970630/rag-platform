package datasource

import (
	"context"
	"testing"
)

type fakeConnector struct {
	manifestCalls int
	fileCalls     int
	testCalls     int
}

func (f *fakeConnector) Type() string { return "fake_source" }

func (f *fakeConnector) NormalizeConfig(input ConnectorConfig, _ int) (ConnectorConfig, error) {
	return input, nil
}

func (f *fakeConnector) ValidateCredential(_ *Credentials) error { return nil }

func (f *fakeConnector) FetchManifest(_ context.Context, _ *Fetcher, connectorID string, _ ConnectorConfig, _ *Credentials) (Manifest, string, error) {
	f.manifestCalls++
	return Manifest{Items: []ManifestItem{{ExternalID: connectorID}}}, "hash", nil
}

func (f *fakeConnector) FetchFile(_ context.Context, _ *Fetcher, _ string, _ ConnectorConfig, item ManifestItem, _ *Credentials) (RemoteFile, error) {
	f.fileCalls++
	return RemoteFile{ContentHash: item.ExternalID}, nil
}

func (f *fakeConnector) TestConnection(_ context.Context, _ *Fetcher, _ string, _ ConnectorConfig, _ *Credentials) (TestResult, error) {
	f.testCalls++
	return TestResult{OK: true, SampleCount: 1}, nil
}

func TestConnectorFactoryContract(t *testing.T) {
	fake := &fakeConnector{}
	if err := RegisterConnectorFactory(func() Connector { return fake }); err != nil {
		t.Fatalf("register fake connector: %v", err)
	}
	port, ok := ConnectorFor(" FAKE_SOURCE ")
	if !ok {
		t.Fatalf("registered connector type must resolve case-insensitively")
	}
	if port.Type() != "fake_source" {
		t.Fatalf("unexpected connector type %q", port.Type())
	}
	cfg := ConnectorConfig{ManifestURL: "https://example.com/manifest.json"}
	manifest, hash, err := port.FetchManifest(context.Background(), nil, "conn-1", cfg, nil)
	if err != nil || hash != "hash" || len(manifest.Items) != 1 || manifest.Items[0].ExternalID != "conn-1" {
		t.Fatalf("manifest delegation failed: %+v %q %v", manifest, hash, err)
	}
	if _, err := port.FetchFile(context.Background(), nil, "conn-1", cfg, ManifestItem{ExternalID: "item-1"}, nil); err != nil {
		t.Fatalf("file delegation failed: %v", err)
	}
	res, err := port.TestConnection(context.Background(), nil, "conn-1", cfg, nil)
	if err != nil || !res.OK {
		t.Fatalf("test connection delegation failed: %+v %v", res, err)
	}
	if fake.manifestCalls != 1 || fake.fileCalls != 1 || fake.testCalls != 1 {
		t.Fatalf("fake connector was not called: %d %d %d", fake.manifestCalls, fake.fileCalls, fake.testCalls)
	}
	if _, ok := ConnectorFor("missing_source"); ok {
		t.Fatalf("unknown connector type must not resolve")
	}
}

func TestBuiltinConnectorsAreRegistered(t *testing.T) {
	for _, want := range []string{TypeHTTPManifest, TypeS3, TypeEnterpriseDMS, TypeWebDAV} {
		port, ok := ConnectorFor(want)
		if !ok {
			t.Fatalf("connector %q must be registered", want)
		}
		if port.Type() != want {
			t.Fatalf("connector %q reported type %q", want, port.Type())
		}
	}
}
