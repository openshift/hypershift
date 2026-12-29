# HyperShift Backup and Restore E2E Tests

This directory contains end-to-end tests for HyperShift control plane backup and restore functionality using OADP (OpenShift API for Data Protection) and Velero.

## Overview

The backup and restore tests validate the ability to:
- Create backups of HyperShift hosted cluster control planes
- Create scheduled backups using Velero schedules
- Restore control planes from backups after catastrophic failures
- Verify control plane health after backup and restore operations

## Prerequisites

### Required Components

1. **OADP Operator (OADP 1.5 or later)**: Required for the `backup-restore` and `etcd-snapshot` suites on the management cluster. The `standalone-velero` suite runs Velero plus the HyperShift plugin without the OADP operator (used where there is no OLM, such as AKS)
2. **Storage for OADP data**: Might be S3 bucket or other storage
3. **Secret for accessing storage**
4. **Backup Storage Location**: Configured storage location for backups (e.g., S3 bucket for AWS)
5. **DataProtectionApplication**: Required for standard backup/restore tests; deploys the Velero pod
6. **HyperShift CLI**: The `hypershift` binary must be available in your PATH
7. **Supported platforms**: See [Provider and suite coverage](#provider-and-suite-coverage).

### Provider and suite coverage

All backup/restore CI jobs are **periodics only**; none of these suites gate merges.

| Label | Approach | Hosted cluster platforms |
| --- | --- | --- |
| `backup-restore` | OADP operator, same management cluster | AWS, Azure (self-managed, including an ARO management cluster), Agent, KubeVirt |
| `etcd-snapshot` | OADP operator, etcd snapshot method | AWS, Azure (requires the `HCPEtcdBackup` CRD) |
| `cross-cluster-restore` | OADP operator, restore on a different management cluster | AWS |
| `standalone-velero` (also labelled `backup-restore`) | Velero + HyperShift plugin, no OADP operator | Azure on an AKS management cluster |

Platforms that are not covered skip cleanly with a "not supported on platform" message instead of failing:

* **OpenStack** and **IBMCloud (including PowerVS)**: no CI infrastructure.
* **GCP**: not covered. The HyperShift OADP plugin rejects GCP hosted clusters during backup and restore validation (`unsupported platform type GCP`), so GCP coverage depends on plugin support landing first.

### OADP and Velero version matrix

OADP and Velero versions follow the OCP release under test and the OADP team's supportability guidance; they are not chosen freely. The minimum supported baseline is **OADP 1.5**. OADP versions below 1.5 and Velero 1.13 are out of scope.

| OCP release | OADP | Velero | Azure Velero plugin (standalone) | Providers | Status |
| --- | --- | --- | --- | --- | --- |
| 4.21 (`oadp-1.5` plugin branch) | 1.5 (`stable-1.5`, 1.5.9) | 1.16 (1.16.2) | v1.12.x | ARO (OADP operator); AKS (standalone Velero). The existing AWS plugin periodic is not yet aligned to this row. | Pending OADP team sign-off |
| 5.1 (`main`) | 1.6 (1.6.2) proposed | 1.18 (1.18.4) proposed | v1.14.x proposed | Not yet wired in CI | Proposed, pending OADP team sign-off |

The OADP-to-Velero pairing comes from the `oadp-1.5` and `oadp-1.6` branches of `openshift/oadp-operator`. The Azure plugin pairing comes from the compatibility table in `vmware-tanzu/velero-plugin-for-microsoft-azure` (v1.12.x with Velero 1.16.x, v1.14.x with Velero 1.18.x). The HyperShift OADP plugin `main` branch builds against Velero 1.18.

The Velero server version asserted by the `standalone-velero` suite is set per job with `E2E_EXPECTED_VELERO_VERSION`, so the matrix is enforced from the CI configuration rather than hardcoded in the tests.

#### Platform-specific Prerequisites

This section includes platform-specific configurations for some of the prerequisites above.

##### AWS

* S3 bucket

```bash
region="<aws_region>"
bucket_name="<s3_bucket_name>"

aws s3api create-bucket --bucket $bucket_name --region $region
```

* Secret:

```bash
secret_data="$(base64 -w 0 ~/.aws/credentials)"
cluster_name="<cluster name>"

cat <<EOF | oc apply -f -
apiVersion: v1
data:
 credentials: $secret_data
kind: Secret
metadata:
 name: $cluster_name
 namespace: openshift-adp
type: Opaque
```


* DataProtectionApplication

```bash
cat <<EOF | oc apply -f -
apiVersion: oadp.openshift.io/v1alpha1
kind: DataProtectionApplication
metadata:
  name: dpa-instance
  namespace: openshift-adp
spec:
  backupImages: false
  configuration:
    nodeAgent:
      enable: true
      uploaderType: kopia
    velero:
      customPlugins:
        - name: hypershift-oadp-plugin
          image: quay.io/konveyor/hypershift-oadp-plugin:latest
      defaultPlugins:
        - openshift
        - aws
        - csi
        - kubevirt
      disableFsBackup: false
      resourceTimeout: 2h
      noDefaultBackupLocation: true
      logLevel: debug
EOF
```

Note: For OpenShift ADP 1.5+, the customPlugins might be left out. Instead, the hypershift plugin can be listed directly under defaultPlugins as follows. This will use the default hypershift plugin version:
```
      defaultPlugins:
        - openshift
        - aws
        - csi
        - kubevirt
        - hypershift
```

* BackupStorageLocation

```bash
bucket_name="<s3_bucket_name>"
cluster_name="<cluster_name>"
region="<aws_region>"
profile="<profile in AWS credentials file to be used>"

cat <<EOF | oc apply -f -
apiVersion: velero.io/v1
kind: BackupStorageLocation
metadata:
 name: $cluster_name
 namespace: openshift-adp
spec:
 provider: aws
 objectStorage:
   bucket: $bucket_name
   prefix: backup-objects
 credential:
   name: $cluster_name
   key: credentials
 config:
   region: $region
   profile: $profile
EOF
```

##### Agent and KubeVirt

Agent and KubeVirt platforms might use MinIO as an S3-compatible object store instead of AWS S3. Both platforms use the same OADP setup. In CI, MinIO runs on the virthost at `192.168.111.1:9000`.

* MinIO deployment

Deploy MinIO as a container (adjust credentials and bucket name as needed):

```bash
minio_user="admin"
minio_password="admin123"
bucket_name="oadp-backup"

mkdir -p /opt/minio/data
podman network create minio-net 2>/dev/null || true
podman run -d --name minio --network minio-net \
  -p 9000:9000 -p 9001:9001 \
  -e MINIO_ROOT_USER=$minio_user \
  -e MINIO_ROOT_PASSWORD=$minio_password \
  -v /opt/minio/data:/data:z \
  quay.io/minio/minio server /data --console-address ":9001"
# Note: The `:z` volume label is required on SELinux-enabled systems (RHEL, Fedora).

# Create the backup bucket
podman run --rm --network minio-net --entrypoint=/bin/sh quay.io/minio/mc -c "\
  mc alias set myminio http://minio:9000 ${minio_user} ${minio_password} --api s3v4 && \
  mc mb myminio/${bucket_name}"
```

The MinIO endpoint accessible from the management cluster depends on your environment. In CI, it is `192.168.111.1` (the virthost IP). When running locally, use the host IP reachable from the cluster.

* Secret

Create an AWS-format credentials file for MinIO and apply the secret. The variables must match the values used during MinIO deployment:

```bash
minio_user="admin"
minio_password="admin123"
bucket_name="oadp-backup"

cat <<EOF > /tmp/minio-credentials
[default]
aws_access_key_id = $minio_user
aws_secret_access_key = $minio_password
EOF

secret_data="$(base64 -w 0 /tmp/minio-credentials)"

cat <<EOF | oc apply -f -
apiVersion: v1
data:
  credentials: $secret_data
kind: Secret
metadata:
  name: cloud-credentials
  namespace: openshift-adp
type: Opaque
EOF
```

* DataProtectionApplication

The `aws` plugin is used even with MinIO since MinIO is S3-compatible.

```bash
cat <<EOF | oc apply -f -
apiVersion: oadp.openshift.io/v1alpha1
kind: DataProtectionApplication
metadata:
  name: dpa-sample
  namespace: openshift-adp
spec:
  backupImages: false
  configuration:
    nodeAgent:
      enable: true
      uploaderType: kopia
    velero:
      customPlugins:
        - name: hypershift-oadp-plugin
          image: quay.io/konveyor/hypershift-oadp-plugin:latest
      defaultPlugins:
        - openshift
        - aws
        - kubevirt
        - csi
      noDefaultBackupLocation: true
      logLevel: debug
EOF
```

Note: For OpenShift ADP 1.5+, the customPlugins might be left out. Instead, the hypershift plugin can be listed directly under defaultPlugins as follows:
```yaml
      defaultPlugins:
        - openshift
        - aws
        - kubevirt
        - csi
        - hypershift
```

* BackupStorageLocation

Key differences from AWS: `s3ForcePathStyle` is required for MinIO, and `s3Url` must point to the MinIO endpoint.

```bash
minio_endpoint="<minio_host_ip>"
cluster_name="<cluster_name>"

cat <<EOF | oc apply -f -
apiVersion: velero.io/v1
kind: BackupStorageLocation
metadata:
  name: $cluster_name
  namespace: openshift-adp
spec:
  provider: aws
  objectStorage:
    bucket: $bucket_name
    prefix: hcp
  credential:
    name: cloud-credentials
    key: credentials
  config:
    region: minio
    s3ForcePathStyle: "true"
    s3Url: http://${minio_endpoint}:9000
    insecureSkipTLSVerify: "true"
EOF
```

##### Agent Platform Notes

The backup/restore test framework handles these Agent-specific steps automatically:

- **During backup**: AgentMachine and AgentCluster resources are paused with the `cluster.x-k8s.io/paused` annotation to prevent CAPI reconciliation before the backup and unpaused after backup.
- **Before breaking the control plane**: Agents are annotated with `agent-install.openshift.io/skip-spoke-cleanup` and ClusterDeployment is set with `preserveOnDelete` to prevent agents from being unbound and hosts from being rebooted.
- **After restore**: CAPI resources are unpaused because they were backed up while being paused and the restore operation brings them back as paused.

##### KubeVirt Platform Notes

KubeVirt requires no platform-specific pre/post steps beyond the shared OADP setup above.

## Test Structure

The tests follow an ordered, serial execution flow:

### Test Phases

1. **PreBackupControlPlane**: Validates control plane health before backup
2. **SetupContinual**: Starts probers that continually verify the `ReconciliationActive` condition (and, in `standalone-velero`, the guest user workload)
3. **Backup**: Creates a one-time backup, plus a scheduled backup in the OADP-operator suite
4. **VerifyContinual**: Stops the probers and fails if any probe failed while the backup ran
5. **PostBackupControlPlane**: Validates control plane health after backup (and, in `standalone-velero`, that the user workload is unaffected)
6. **BreakControlPlane**: Simulates a catastrophic failure by deleting control plane resources
7. **Restore**: Restores the control plane from the backup
8. **PostRestoreControlPlane**: Validates control plane health after restore (and, in `standalone-velero`, that the user workload and its data are intact)

Every spec first checks that the Velero pod is running. The `standalone-velero` suite does not create a Schedule because the `hypershift create oadp-schedule` command requires the OADP operator and a `DataProtectionApplication`.

The `standalone-velero` suite runs phases 1 to 8 inside a single spec (after a separate read-only check of the Velero version and storage), so `--ginkgo.focus` cannot select the destructive break step without the backup before it and the restore after it. A fallback recovery is registered before the control plane is deleted and attempts a restore if the spec fails afterwards. The backup is deleted during cleanup only once the restore has been verified. Otherwise it is kept, and its name and expiration are logged so the recovery can be retried by hand.

Because Velero can back up and restore without the HyperShift plugin, the spec also checks the plugin itself. Before anything destructive it reads the Velero `ServerStatusRequest` and fails unless `hypershift-oadp-plugin/backup-item-action` and `hypershift-oadp-plugin/restore-item-action` are registered. After the restore it requires the HostedCluster to report the `HostedClusterRestoredFromBackup` condition as `True` with a transition time later than the start of the restore. That condition is only set when the plugin's restore action has annotated the HostedCluster, so it does not hold for a restore done by Velero alone.

The spec also checks that etcd data survived. Before the backup it creates a ConfigMap with a random value through the hosted cluster API and records its UID. After the restore it requires the hosted API to return a ConfigMap with the same UID and value, so a cluster recreated from scratch would fail even if it held matching data.

#### User workload validation

The `standalone-velero` suite creates a stateless Deployment (2 replicas) and a StatefulSet with a 1Gi PVC (guest default StorageClass) in the guest cluster before the backup, and validates them before the backup, after the backup, and after the restore. The StatefulSet writes a random payload to its PVC, and its readiness probe only passes while the PVC file equals the payload in a ConfigMap, so a ready pod after restore shows the PVC data and the restored etcd state agree. While the backup runs, a prober checks the workload every second and the suite fails if it is unavailable for three consecutive checks. The OADP-operator suite does not yet run the workload validation.

### Key Test Operations

#### Catastrophic Failure Simulation

The `BreakControlPlane` phase simulates a disaster by:
1. Deleting the HostedCluster resource
2. Deleting the control plane namespace
3. Deleting the HostedControlPlane resource
4. Forcing deletion by removing finalizers if needed

## Running the Tests

* Build the test binary and run tests in one go

```bash
make test-backup-restore
```

* Build the test binary separately and run tests manually

```bash
# Build the test binary
make backuprestore-e2e

# Run tests
./bin/test-backuprestore \
    --ginkgo.v \
    --e2e.junit-report="/tmp/junit.xml" \
    --ginkgo.label-filter="backup-restore" \
    --ginkgo.fail-fast=true \
    --ginkgo.timeout=2h
```

* Run tests instantly using ginkgo without building the test binary

```bash
go run github.com/onsi/ginkgo/v2/ginkgo \
    --vv --tags=e2ev2,backuprestore \
    --label-filter="backup-restore" \
    --fail-fast=true \
    --timeout=2h \
    ./test/e2e/v2/tests \
    -- --e2e.junit-report="/tmp/junit.xml"
```

* Run a suite other than the OADP-operator `backup-restore` suite by selecting its label. `make test-backup-restore` and `make test-cross-cluster-restore` hardcode their labels. The `standalone-velero` suite (Velero + HyperShift plugin on an AKS management cluster, no OADP operator) also carries the `backup-restore` label, so `make test-backup-restore` selects whichever of the two suites matches the management cluster (the other skips). To run only the standalone suite, select its own label explicitly:

```bash
make backuprestore-e2e

E2E_EXPECTED_VELERO_VERSION="1.16" \
./bin/test-backuprestore \
    --ginkgo.v \
    --e2e.junit-report="/tmp/junit.xml" \
    --ginkgo.label-filter="standalone-velero" \
    --ginkgo.fail-fast=true \
    --ginkgo.timeout=2h
```

The suite skips unless the hosted cluster is on Azure, and it also skips when the management cluster has OLM (detected by the `subscriptions.operators.coreos.com` CRD), because OLM-based clusters such as ARO are covered by the OADP-operator suite. The suite deletes the whole HostedCluster namespace to simulate the failure, so it fails (rather than skips) unless that namespace is dedicated to the hosted cluster under test: it must not be a reserved namespace (`default`, `hypershift`, `kube-*`, `openshift-*`) and must not hold another HostedCluster or another cluster's NodePools. It carries the `lifecycle` label because it mutates the cluster; exclude it from read-only runs with `--ginkgo.label-filter="!lifecycle"`. Conversely, the OADP-operator suite skips on an Azure management cluster without OLM. It expects Velero deployed in the OADP namespace and a `BackupStorageLocation` named `default` backed by Azure Blob storage. CI selects it per job through `BACKUP_RESTORE_LABEL_FILTER` and `E2E_EXPECTED_VELERO_VERSION` in the `openshift/release` job configuration.

### Required Environment Variables

The tests rely on the standard HyperShift E2E test context, which requires:

- `E2E_HOSTED_CLUSTER_NAME`: Name of the HostedCluster to test
- `E2E_HOSTED_CLUSTER_NAMESPACE`: Namespace containing the HostedCluster
- `ARTIFACT_DIR`: Directory to store test artifacts and logs (or default value is used)

The `standalone-velero` suite additionally reads this optional variable:

- `E2E_EXPECTED_VELERO_VERSION`: the Velero server `major.minor` to assert, taken from the [version matrix](#oadp-and-velero-version-matrix). When empty, the version is only logged.

## Artifacts and Logging

Test artifacts are stored in the `ARTIFACT_DIR`:

- `oadp-backup-{namespace}-{name}.log`: Backup creation logs
- `oadp-restore-{namespace}-{name}.log`: Restore creation logs
- `oadp-schedule-{namespace}-{name}.log`: Schedule creation logs

## Known Limitations

1. **Platform Support**: See [Provider and suite coverage](#provider-and-suite-coverage)
2. **Guest Cluster Validation**: Guest cluster health checks are skipped due to OCPBUGS-59876
3. **Continual Operations**: Probes cover the `ReconciliationActive` condition and, in `standalone-velero`, the guest user workload. Data plane probes in the OADP-operator suite are not implemented yet
4. **Serial Execution**: Tests must run serially as it breaks the cluster
5. **Workload Validation**: User workload validation runs only in `standalone-velero`. Data integrity is checked through the PVC payload and a ConfigMap, not an etcd fill and consistency comparison
6. **Informing**: The `standalone-velero` suite carries the `Informing` label while it is new, so its failures are reported but do not fail the job
