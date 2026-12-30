	rm.addRoutesToStatus(ko, *resp.RouteTable)
	
	if rm.requiredFieldsMissingForCreateRoute(&resource{ko}) {
		return nil, ackerr.NotFound
	}

	if len(desired.ko.Spec.Routes) > 0 {
		//desired routes are overwritten by RouteTable's default route
		ko.Spec.Routes = append(ko.Spec.Routes, desired.ko.Spec.Routes...)
		copy := ko.DeepCopy()
		if err := rm.createRoutes(ctx, &resource{copy}); err != nil {
			return nil, err
		}
		expectRoutesInStatus(&resource{ko})
	}

	if tagsEqual(desired.ko.Spec.Tags, ko.Spec.Tags) {
		// if desired tags and response tags are equal,
		// then assign desired tags to maintain tag order
		ko.Spec.Tags = desired.ko.Spec.Tags
	}
