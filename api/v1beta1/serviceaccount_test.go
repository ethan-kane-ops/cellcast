package v1beta1

import "testing"

func TestServiceAccountFor(t *testing.T) {
	trust := &KubernetesTrust{
		ServiceAccountName: "deployer",
		Namespace:          "apps",
		AllowedServiceAccounts: []ServiceAccountReference{
			{Namespace: "apps", Name: "reader"},
			{Namespace: "batch", Name: "runner"},
		},
	}

	tests := []struct {
		name   string
		want   *ServiceAccountReference
		wantOK bool
		wantSA ServiceAccountReference
	}{
		{
			name:   "a policy naming none gets the default",
			want:   nil,
			wantOK: true,
			wantSA: ServiceAccountReference{Namespace: "apps", Name: "deployer"},
		},
		{
			name:   "naming the default needs no allow-list entry",
			want:   &ServiceAccountReference{Namespace: "apps", Name: "deployer"},
			wantOK: true,
			wantSA: ServiceAccountReference{Namespace: "apps", Name: "deployer"},
		},
		{
			name:   "a listed account",
			want:   &ServiceAccountReference{Namespace: "batch", Name: "runner"},
			wantOK: true,
			wantSA: ServiceAccountReference{Namespace: "batch", Name: "runner"},
		},
		{
			name: "an unlisted account",
			want: &ServiceAccountReference{Namespace: "apps", Name: "admin"},
		},
		{
			name: "a listed name in another namespace",
			want: &ServiceAccountReference{Namespace: "apps", Name: "runner"},
		},
		{
			name: "the default name in another namespace",
			want: &ServiceAccountReference{Namespace: "kube-system", Name: "deployer"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := trust.ServiceAccountFor(tt.want)
			if ok != tt.wantOK {
				t.Fatalf("ServiceAccountFor(%+v) ok = %v, want %v", tt.want, ok, tt.wantOK)
			}
			if ok && got != tt.wantSA {
				t.Errorf("ServiceAccountFor(%+v) = %+v, want %+v", tt.want, got, tt.wantSA)
			}
			if !ok && got != (ServiceAccountReference{}) {
				t.Errorf("a refusal returned %+v, want the zero value so nothing can mint from it", got)
			}
		})
	}
}

func TestServiceAccountForNilTrustRefusesANamedAccount(t *testing.T) {
	var trust *KubernetesTrust
	if _, ok := trust.ServiceAccountFor(&ServiceAccountReference{Namespace: "apps", Name: "deployer"}); ok {
		t.Fatal("a trust configuration with no kubernetes block permitted a named service account")
	}
	if _, ok := trust.ServiceAccountFor(nil); ok {
		t.Fatal("a trust configuration with no kubernetes block resolved a default service account")
	}
}
