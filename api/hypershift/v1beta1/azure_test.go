package v1beta1

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestAzurePrivateLinkSpecSerializationCompatibility(t *testing.T) {
	type previousPrivateLinkSpec struct {
		NATSubnetID                    AzureSubnetResourceID `json:"natSubnetID,omitempty"`
		AdditionalAllowedSubscriptions []AzureSubscriptionID `json:"additionalAllowedSubscriptions,omitempty"`
	}

	const subnetPrefix = "/subscriptions/12345678-1234-5678-9012-123456789012/resourceGroups/test-rg/providers/Microsoft.Network/virtualNetworks/test-vnet/subnets/"
	previous := previousPrivateLinkSpec{
		NATSubnetID:                    subnetPrefix + "nat",
		AdditionalAllowedSubscriptions: []AzureSubscriptionID{"12345678-1234-5678-9012-123456789012"},
	}
	previousJSON, err := json.Marshal(previous)
	if err != nil {
		t.Fatal(err)
	}

	var current AzurePrivateLinkSpec
	if err := json.Unmarshal(previousJSON, &current); err != nil {
		t.Fatal(err)
	}
	if current.GuestPrivateEndpointSubnets != (AzureGuestPrivateEndpointSubnets{}) {
		t.Fatalf("existing configuration acquired endpoint subnet overrides: %+v", current.GuestPrivateEndpointSubnets)
	}
	currentJSON, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	if string(currentJSON) != string(previousJSON) {
		t.Fatalf("omitted endpoint subnets changed the wire format: got %s, want %s", currentJSON, previousJSON)
	}

	current.GuestPrivateEndpointSubnets = AzureGuestPrivateEndpointSubnets{
		APIServerSubnetID:   subnetPrefix + "api-ingress",
		OAuthServerSubnetID: subnetPrefix + "oauth-ingress",
	}
	currentJSON, err = json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	var decoded AzurePrivateLinkSpec
	if err := json.Unmarshal(currentJSON, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.GuestPrivateEndpointSubnets != current.GuestPrivateEndpointSubnets {
		t.Fatalf("endpoint subnet overrides did not round trip: got %+v, want %+v", decoded.GuestPrivateEndpointSubnets, current.GuestPrivateEndpointSubnets)
	}

	var rolledBack previousPrivateLinkSpec
	if err := json.Unmarshal(currentJSON, &rolledBack); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rolledBack, previous) {
		t.Fatalf("previous API type decoded different settings: got %+v, want %+v", rolledBack, previous)
	}
}
