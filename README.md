# Holub

A self-hosted mail server in one Go binary: direct SMTP delivery, IMAP for ordinary mail clients, JMAP, and a modern web interface built with [templ](https://templ.guide), [Datastar](https://data-star.dev) and the [ruta](https://github.com/infoma-tech/ruta) design system. Storage is built in (one SQLite file per account), so there is no external database to run. It starts as a single pod in Kubernetes and is designed to grow by spreading accounts over more pods.

Status: early. It receives, stores and sends mail, serves IMAP and JMAP and has a web interface, but it has not been tried with other mail servers on the internet yet.

- [Architecture](docs/architecture.md)
- [MVP and milestones](docs/mvp.md)
- [M0 spikes](docs/spikes.md)

## Install in Kubernetes

You need:

- a public IP address with port 25 open in both directions, and its reverse DNS pointing to the mail host (`mx.example.org`). Many providers open port 25 only on request. Outgoing connections must leave from the same address;
- a load balancer that gives the Service this address and keeps the senders' addresses;
- block storage for the volume, not NFS;
- an ingress controller, and publicly trusted certificates, for example from [cert-manager](https://cert-manager.io).

```yaml
# values.yaml
hostname: mx.example.org          # the MX host
publicIPs: [192.0.2.1]
domains: [example.org]
tls:
  issuerRef: {name: letsencrypt, kind: ClusterIssuer}   # or secretName: an existing Secret
ingress:
  host: mail.example.org          # the web interface
  annotations:
    cert-manager.io/cluster-issuer: letsencrypt
```

```sh
helm install holub oci://ghcr.io/infoma-tech/charts/holub -f values.yaml
# before the first release: build the image, push it to your registry, and use
# helm install holub ./charts/holub -f values.yaml --set image.repository=…,image.tag=…

alias holub='kubectl exec -i holub-0 -- holub'
holub admin domain add example.org
holub dns example.org                         # publish these records
holub admin account add ann@example.org
holub admin account grant ann@example.org     # may administer the server
holub admin account password ann@example.org  # prints a password for the web
```

Also publish an address record for `mail.example.org` that points to the ingress. The pod starts as soon as the certificate for `mx.example.org` exists. If your issuer checks names over HTTP, `mx.example.org` has to reach the ingress for that; a DNS check has no such need.

Then log in at https://mail.example.org. Everything else is there: more accounts, addresses, domains, and passwords for mail programs under Settings.

There is always one pod. A restart is a short pause, and other servers deliver again what they could not in the meantime.

## Monitoring

Administration → Monitoring shows whether DNS records, reverse DNS, the certificate and the storage are as they should be, the traffic of the last day and month, and why mail was not delivered.

The same is there for Prometheus: port 9090 of the pod serves `/metrics`, and no Service or ingress exposes it. Counters and gauges start with `holub_`. With `metrics.dashboard.enabled: true` the chart also creates a ConfigMap with a [Grafana dashboard](charts/holub/dashboards/holub.json). Outside Kubernetes, set `metrics.listen`.

The checks have to see what other mail servers see. If the DNS of your network has its own answers for your names or addresses, set `monitor.resolver` to a public server, such as `1.1.1.1:53`.

These are worth an alert:

| Expression | Meaning |
|---|---|
| `holub_dns_check_ok == 0` | other servers may refuse the mail |
| `holub_queue_oldest_seconds > 6 * 3600` | mail does not get out |
| `increase(holub_recipients_total{result="bounced"}[1h]) > 5` | many messages are refused elsewhere |
| `holub_certificate_expiry_timestamp_seconds - time() < 14 * 86400` | the certificate was not renewed |
| `holub_storage_free_bytes / holub_storage_size_bytes < 0.1` | the volume fills up |

## Back up and restore

```sh
holub backup > holub.tar      # while the server runs
```

The file has all mail, the DKIM keys and the hashes of the passwords, so store it as a secret. To restore it, install the chart again on a new volume, add nothing, and:

```sh
holub restore < holub.tar
kubectl delete pod holub-0    # the new pod takes the restored data
```

## Move from another server

```sh
echo "$PASSWORD" | holub import ann@example.org imaps://ann%40old.example@imap.old.example
```

The user name in the address is written with `%40` for `@`. The import copies all mailboxes with flags and dates and leaves the old server as it is. Run it once, point the MX record here, and run it again for the mail that came in between.

## Try it without Kubernetes

```yaml
# holub.yaml
hostname: mx.example.org
publicIPs: [192.0.2.1]
dataDir: ./data
smtp:
  listen: ":2525"   # :25 in production
tls: {cert: tls.crt, key: tls.key}   # without it, mail programs cannot log in
http:
  listen: ":8080"   # behind an ingress with TLS; hostname, if it has another name
# also: metrics.listen ":9090", submission.listen ":465", submission.startTLS ":587", imap.listen ":993"
```

```sh
go build ./cmd/holub
./holub -config holub.yaml admin domain add example.org
./holub -config holub.yaml admin account add ann@example.org
./holub -config holub.yaml admin account grant ann@example.org      # may administer the server
./holub -config holub.yaml admin account password ann@example.org   # prints a password for the web
./holub -config holub.yaml dns example.org
./holub -config holub.yaml serve
```

Then open http://localhost:8080. Browsers keep the login only over HTTPS or on `localhost`. Mail programs get passwords of their own under Settings; JMAP clients use the same ones.

`make check` runs the formatter, vet and tests, and checks that the generated templates are up to date.

## License

MIT.
