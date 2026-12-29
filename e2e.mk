# e2e.mk
# Make configuration that effects E2E behaviors should go in here,
# to allow us to maintain the core Makefile without having to execute
# long-running E2E jobs every time that file changes

##@ E2E Testing:

.PHONY: test-e2e-run
test-e2e-run: generate-e2e-templates install-tools create-bootstrap ## Run e2e tests.
	if [ "$(MGMT_CLUSTER_TYPE)" == "aks" ]; then \
		source ./scripts/peer-vnets.sh && source_tilt_settings tilt-settings.yaml; \
	fi; \
	$(ENVSUBST) < $(E2E_CONF_FILE) > $(E2E_CONF_FILE_ENVSUBST) && \
	if [ -z "${AZURE_CLIENT_ID_USER_ASSIGNED_IDENTITY}" ]; then \
		export AZURE_CLIENT_ID_USER_ASSIGNED_IDENTITY=$(shell cat $(AZURE_IDENTITY_ID_FILEPATH)); \
	fi; \
	$(GINKGO) -v --trace --timeout=4h --tags=e2e --focus="$(GINKGO_FOCUS)" --skip="$(GINKGO_SKIP)" --nodes=$(GINKGO_NODES) --no-color=$(GINKGO_NOCOLOR) --output-dir="$(ARTIFACTS)" --junit-report="junit.e2e_suite.1.xml" $(GINKGO_ARGS) ./test/e2e -- \
		-e2e.artifacts-folder="$(ARTIFACTS)" \
		-e2e.config="$(E2E_CONF_FILE_ENVSUBST)" \
		-e2e.skip-log-collection="$(SKIP_LOG_COLLECTION)" \
		-e2e.skip-resource-cleanup=$(SKIP_CLEANUP) -e2e.use-existing-cluster=$(SKIP_CREATE_MGMT_CLUSTER) $(E2E_ARGS)

# ARO_HCP_E2E_ASSIGNABLE_ROLE_IDS are the roles the ARO HCP cluster template assigns to the cluster's managed identities,
# which kind-with-registry.sh lets the E2E identity assign: Reader, Key Vault Crypto Officer, Key Vault Crypto User,
# and the Azure Red Hat OpenShift Federated Credential, Hosted Control Planes Cluster API Provider, Control
# Plane Operator, Cloud Controller Manager, Ingress Operator, File Storage Operator, Image Registry Operator, Network
# Operator and Service Managed Identity roles.
ARO_HCP_E2E_ASSIGNABLE_ROLE_IDS := acdd72a7-3385-48ef-bd42-f606fba81ae7,14b46e9e-c2b7-41b4-b07b-48a6ebf60603,12338af0-0e69-4776-bea7-57ae8d297424,ef318e2a-8334-4a05-9e4a-295a196c6a6e,88366f10-ed47-4cc0-9fab-c8a06148393e,fc0c873f-45e9-4d0d-a7d1-585aab30c6ed,a1f96423-95ce-4224-ab27-4e3dc72facd4,0336e1d3-7a87-462b-b6db-342b63f7802c,0d7aedc0-15fd-4a67-a412-efad370c947e,8b32b316-c2f5-4ddf-b05b-83dacd2d08b5,be7a6435-15ae-4171-8f30-4a343eff9e8f,c0ff367d-66d8-445e-917c-583feb0ef0d4

.PHONY: test-e2e-aro-hcp
test-e2e-aro-hcp: ## Run the opt-in ARO HCP lifecycle E2E test.
	@test -n "$${AZURE_SUBSCRIPTION_ID:-}" || { echo "AZURE_SUBSCRIPTION_ID must be set" >&2; exit 1; }
	@test -n "$${AZURE_TENANT_ID:-}" || { echo "AZURE_TENANT_ID must be set" >&2; exit 1; }
	@test -n "$${AZURE_LOCATION:-}" || { echo "AZURE_LOCATION must be set to an ARO HCP-supported region" >&2; exit 1; }
	@test -n "$${ARO_HCP_E2E_EXTERNAL_AUTH_CLIENT_ID:-}" || { echo "ARO_HCP_E2E_EXTERNAL_AUTH_CLIENT_ID must be set to a pre-registered Microsoft Entra application client ID" >&2; exit 1; }
	ADDITIONAL_ASSIGNABLE_ROLE_IDS='$(ARO_HCP_E2E_ASSIGNABLE_ROLE_IDS)' \
	ADDITIONAL_ASO_CRDS='authorization.azure.com/RoleAssignment;keyvault.azure.com/Vault;keyvault.azure.com/VaultKey;managedidentity.azure.com/UserAssignedIdentity;network.azure.com/NetworkSecurityGroup;redhatopenshift.azure.com/HcpOpenShiftCluster;redhatopenshift.azure.com/HcpOpenShiftClustersExternalAuth;redhatopenshift.azure.com/HcpOpenShiftClustersNodePool' EXP_ARO=true GINKGO_FOCUS="ARO HCP E2E" GINKGO_NODES=1 SKIP_CLEANUP="$${SKIP_CLEANUP:-false}" $(MAKE) test-e2e-skip-push

.PHONY: test-e2e-run-cleanup
test-e2e-run-cleanup: ## Run e2e cleanup tasks.
	$(MAKE) cleanup-workload-identity || true
	$(MAKE) clean-release-git || true
	if [ "$(MGMT_CLUSTER_TYPE)" == "aks" ] && [ "$(SKIP_CLEANUP)" != "true" ]; then \
		echo "Cleaning up AKS management cluster..."; \
		$(MAKE) aks-delete || true; \
	fi

.PHONY: test-e2e
test-e2e: ## Run "docker-build" and "docker-push" rules then run e2e tests.
	PULL_POLICY=IfNotPresent MANAGER_IMAGE=$(CONTROLLER_IMG)-$(ARCH):$(TAG) \
	$(MAKE) docker-build docker-push \
	test-e2e-run;

.PHONY: test-e2e-skip-push
test-e2e-skip-push: ## Run "docker-build" rule then run e2e tests.
	PULL_POLICY=IfNotPresent MANAGER_IMAGE=$(CONTROLLER_IMG)-$(ARCH):$(TAG) \
	$(MAKE) docker-build \
	test-e2e-run;

.PHONY: test-e2e-skip-build-and-push
test-e2e-skip-build-and-push:
	$(MAKE) set-manifest-image MANIFEST_IMG=$(CONTROLLER_IMG)-$(ARCH) MANIFEST_TAG=$(TAG) TARGET_RESOURCE="./config/capz/manager_image_patch.yaml"
	$(MAKE) set-manifest-pull-policy TARGET_RESOURCE="./config/capz/manager_pull_policy.yaml" PULL_POLICY=IfNotPresent
	MANAGER_IMAGE=$(CONTROLLER_IMG)-$(ARCH):$(TAG) \
	$(MAKE) test-e2e-run;

.PHONY: test-e2e-custom-image
test-e2e-custom-image: ## Run e2e tests with a custom image format (use MANAGER_IMAGE env var).
	@if [ -z "$(MANAGER_IMAGE)" ]; then \
		echo "MANAGER_IMAGE must be set"; \
		exit 1; \
	fi
	$(MAKE) set-manifest-image MANIFEST_IMG=$(shell echo $(MANAGER_IMAGE) | sed -E "s/^(.*):(.*)$$/\1/") MANIFEST_TAG=$(shell echo $(MANAGER_IMAGE) | sed -E "s/^(.*):(.*)$$/\2/") TARGET_RESOURCE="./config/capz/manager_image_patch.yaml"
	$(MAKE) set-manifest-pull-policy TARGET_RESOURCE="./config/capz/manager_pull_policy.yaml" PULL_POLICY=IfNotPresent
	$(MAKE) test-e2e-run;
