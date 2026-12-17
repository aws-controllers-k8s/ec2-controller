	// Here we want to check if the instance is terminated(deleted)
	// returning NotFound will trigger a create
	if needsRestart(ko) {
		return nil, ackerr.NotFound
	}

	setAdditionalFields(resp.Reservations[0].Instances[0], ko)

	if !isRunning(ko) {
		ackcondition.SetSynced(&resource{ko}, corev1.ConditionFalse, nil, aws.String("waiting for resource to be running"))
	}
	
	if tagsEqual(r.ko.Spec.Tags, ko.Spec.Tags) {
		// if resource's initial tags and response tags are equal,
		// then assign resource's tags to maintain tag order
		ko.Spec.Tags = r.ko.Spec.Tags
	}

	// DescribeInstances returns only the profile's ARN. Keep the spec's form
	// of the profile when it names the same one, so a profile set by name
	// doesn't show a difference on every reconcile. A spec without a profile
	// doesn't manage it, so a profile attached outside the controller is kept.
	ko.Spec.IAMInstanceProfile = keepIAMInstanceProfileSpec(r.ko.Spec.IAMInstanceProfile, ko.Spec.IAMInstanceProfile)
