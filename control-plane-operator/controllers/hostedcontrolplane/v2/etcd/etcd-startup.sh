# Peers and remote clients connect to the management pod IP.
listen_host="${POD_IP}"
case "${POD_IP}" in
  *:*) listen_host="[${POD_IP}]" ;;
esac
export ETCD_LISTEN_PEER_URLS="https://${listen_host}:2380"
export ETCD_LISTEN_CLIENT_URLS="https://${listen_host}:2379,https://localhost:2379"
ETCD_INITIAL_CLUSTER_STATE="$(cat /etc/etcd/clusterstate/state)" exec /usr/bin/etcd
