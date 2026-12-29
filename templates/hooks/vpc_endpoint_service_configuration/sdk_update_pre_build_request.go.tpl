
	updated = &resource{desired.ko.DeepCopy()}
	// Only continue if the VPC Endpoint Service is in 'Available' state
	if *latest.ko.Status.ServiceState != "Available" {
		return updated, requeueWaitNotAvailable
	}

	if delta.DifferentAt("Spec.Tags") {
		if err := syncTags(
			ctx, rm.sdkapi, rm.metrics, *latest.ko.Status.ServiceID,
			desired.ko.Spec.Tags, latest.ko.Spec.Tags,
		); err != nil {
			return nil, err
		}
	}

	if delta.DifferentAt("Spec.AllowedPrincipals") {
		if desired, err := rm.syncAllowedPrincipals(ctx, desired, latest); err != nil {
			// This causes a requeue and the rest of the fields will be synced on the next reconciliation loop
			updated = &resource{desired.ko.DeepCopy()}
			ackcondition.SetSynced(updated, corev1.ConditionFalse, nil, nil)
			return updated, err
		}
	}

	if delta.DifferentAt("Spec.SupportedRegions") {
		if err := rm.syncSupportedRegions(ctx, desired, latest); err != nil {
			updated = &resource{desired.ko.DeepCopy()}
			ackcondition.SetSynced(updated, corev1.ConditionFalse, nil, nil)
			return updated, err
		}
	}

	// Only continue if something other than Tags or certain fields has changed in the Spec
	exceptPaths := []string{"Spec.Tags", "Spec.AllowedPrincipals", "Spec.SupportedRegions"}
	if len(desired.ko.Spec.SupportedIPAddressTypes) == 0 {
		// Not managed, see setModifiedFields
		exceptPaths = append(exceptPaths, "Spec.SupportedIPAddressTypes")
	}
	if !delta.DifferentExcept(exceptPaths...) {
		return updated, nil
	}
