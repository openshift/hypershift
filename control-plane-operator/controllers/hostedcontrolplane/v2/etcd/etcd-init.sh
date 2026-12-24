# If /var/lib/data is not empty we exit early, since this means an etcd database already exists
mkdir -p /var/lib/data
[ "$(ls -A /var/lib/data)" ] && echo "/var/lib/data not empty, not restoring snapshot" && exit 0

RESTORE_URL_VAR="RESTORE_URL_ETCD"
RESTORE_URL=${!RESTORE_URL_VAR}

# Only https:// URLs can be downloaded here. The OADP restore plugin converts s3:// URLs to
# presigned https:// URLs; an s3:// URL set directly on the HostedCluster is not converted.
# Never print the URL: the query string of a presigned URL contains credentials.
case "${RESTORE_URL}" in
  https://*) ;;
  s3://*)
    echo "ERROR: restoreSnapshotURL scheme s3 is not supported by etcd-init; set a presigned https:// URL"
    exit 1
    ;;
  *)
    echo "ERROR: restoreSnapshotURL scheme is not supported by etcd-init; set a presigned https:// URL"
    exit 1
    ;;
esac

# ETCD_INIT_TRUSTED_CA_FILE is set when the hosted control plane configures additionalTrustBundle or
# proxy trustedCA. curl --cacert replaces the default trust store, so the image CA bundle is combined
# with the trusted CA bundle to keep trusting public endpoints such as presigned AWS S3 URLs.
CA_FILE=""
if [ -n "${ETCD_INIT_TRUSTED_CA_FILE:-}" ]; then
  if [ -s "${ETCD_INIT_TRUSTED_CA_FILE}" ]; then
    SYSTEM_CA_FILE=""
    for f in /etc/pki/tls/certs/ca-bundle.crt /etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem; do
      if [ -s "${f}" ]; then
        SYSTEM_CA_FILE="${f}"
        break
      fi
    done
    if [ -z "${SYSTEM_CA_FILE}" ]; then
      echo "ERROR: the image CA bundle was not found; cannot combine it with the hosted control plane trusted CA bundle"
      exit 1
    fi
    CA_DIR="$(mktemp -d /tmp/etcd-init-ca.XXXXXX)"
    trap 'rm -rf "${CA_DIR}"' EXIT
    CA_FILE="${CA_DIR}/ca-bundle.crt"
    # curl rejects the whole file if any certificate in it cannot be parsed. The echo keeps the bundles
    # apart if the image bundle does not end with a newline, and sed splits certificates that the
    # trusted CA bundle joins without a newline.
    { cat "${SYSTEM_CA_FILE}"; echo; sed 's/-----END CERTIFICATE-----/&\
/g' "${ETCD_INIT_TRUSTED_CA_FILE}"; } > "${CA_FILE}"
    echo "INFO: downloading the snapshot with the image CA bundle and the hosted control plane trusted CA bundle"
  else
    echo "WARNING: the hosted control plane trusted CA bundle is missing or empty; downloading the snapshot with the image default CA bundle"
  fi
fi

# When downloading from S3, curl can succeed even if the object doesn't exist
# and also when a pre-signed URL is expired.
# In this case we get an XML file which can be detected with `file` so we show
# the contents via the logs then exit with an error status
if [ -n "${CA_FILE}" ]; then
  curl --cacert "${CA_FILE}" -o /tmp/snapshot "${RESTORE_URL}"
else
  curl -o /tmp/snapshot "${RESTORE_URL}"
fi
head -c 5 /tmp/snapshot | grep -q '<?xml' && cat /tmp/snapshot && exit 1

# etcd 3.6+ (OCP 4.21+) moved snapshot restore/status from etcdctl to etcdutl.
# Restore to a staging directory first so a mid-write failure does not corrupt /var/lib/data.
# HOSTNAME, HCP_NAMESPACE, and ETCD_INITIAL_CLUSTER are injected by buildEtcdInitContainer
# so each pod restores a uniquely identified member rather than the same
# 1-member default, which would cause a split-brain cluster.
PEER_URL="https://${HOSTNAME}.etcd-discovery.${HCP_NAMESPACE}.svc:2380"

rm -rf /var/lib/restore
if [ -x /usr/bin/etcdutl ]; then
  echo "INFO: using etcdutl (etcd 3.6+)"
  etcdutl snapshot status /tmp/snapshot -w table
  etcdutl snapshot restore /tmp/snapshot \
    --data-dir=/var/lib/restore \
    --name "${HOSTNAME}" \
    --initial-advertise-peer-urls "${PEER_URL}" \
    --initial-cluster "${ETCD_INITIAL_CLUSTER}" \
    --initial-cluster-token "${HCP_NAMESPACE}" \
    --bump-revision 1000000000 --mark-compacted
elif [ -x /usr/bin/etcdctl ]; then
  echo "INFO: using etcdctl (etcd 3.5.x)"
  env ETCDCTL_API=3 /usr/bin/etcdctl -w table snapshot status /tmp/snapshot
  env ETCDCTL_API=3 /usr/bin/etcdctl snapshot restore /tmp/snapshot \
    --data-dir=/var/lib/restore \
    --name "${HOSTNAME}" \
    --initial-advertise-peer-urls "${PEER_URL}" \
    --initial-cluster "${ETCD_INITIAL_CLUSTER}" \
    --initial-cluster-token "${HCP_NAMESPACE}" \
    --bump-revision 1000000000 --mark-compacted
else
  echo "ERROR: neither etcdutl nor etcdctl found in the container image"
  exit 1
fi

rm -rf /var/lib/data
mv /var/lib/restore /var/lib/data
