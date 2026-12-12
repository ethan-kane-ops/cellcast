package v1beta1

// ServiceAccountFor resolves the service account a credential minted under
// this configuration acts as, for a policy asking for want.
//
// A nil want is a policy that names no account, and gets ServiceAccountName.
// A named account must be ServiceAccountName or appear in
// AllowedServiceAccounts, matched on namespace and name together. ok is false
// otherwise, and the returned reference is then the zero value, so a caller
// that ignores ok has nothing to mint for.
//
// It lives on the API type because the placement engine, the broker and the
// PlacementPolicy controller all ask this question, and three copies of an
// allow-list check are how one of them comes to disagree.
func (k *KubernetesTrust) ServiceAccountFor(want *ServiceAccountReference) (ServiceAccountReference, bool) {
	if k == nil {
		return ServiceAccountReference{}, false
	}
	def := ServiceAccountReference{Namespace: k.Namespace, Name: k.ServiceAccountName}
	if want == nil || *want == def {
		return def, true
	}
	for _, allowed := range k.AllowedServiceAccounts {
		if allowed == *want {
			return allowed, true
		}
	}
	return ServiceAccountReference{}, false
}

// MintAsServiceAccount is the service account the policy names, nil when it
// names none.
func (s *PlacementPolicySpec) MintAsServiceAccount() *ServiceAccountReference {
	if s.MintAs == nil {
		return nil
	}
	sa := s.MintAs.ServiceAccount
	return &sa
}
