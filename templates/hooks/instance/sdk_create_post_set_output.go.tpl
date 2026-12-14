
	setAdditionalFields(resp.Instances[0], ko)
	
	if tagsEqual(desired.ko.Spec.Tags, ko.Spec.Tags) {
		// if desired tags and response tags are equal,
		// then assign desired tags to maintain tag order
		ko.Spec.Tags = desired.ko.Spec.Tags
	}

	// RunInstances returns only the profile's ARN, if any. Keep the desired
	// profile so the spec isn't overwritten after create.
	if desired.ko.Spec.IAMInstanceProfile != nil {
		ko.Spec.IAMInstanceProfile = desired.ko.Spec.IAMInstanceProfile.DeepCopy()
	}

	// SourceDestCheck cannot be set at launch; apply it after create.
	if desired.ko.Spec.SourceDestCheckEnabled != nil {
		ko.Spec.SourceDestCheckEnabled = desired.ko.Spec.SourceDestCheckEnabled
		msg := "Instance is pending update for SourceDestCheckEnabled"
		ackcondition.SetSynced(&resource{ko}, corev1.ConditionFalse, &msg, nil)
	}