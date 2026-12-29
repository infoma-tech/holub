# Holub

A self-hosted mail server in one Go binary: direct SMTP delivery, IMAP for ordinary mail clients, JMAP, and a modern web interface built with [templ](https://templ.guide), [Datastar](https://data-star.dev) and the [ruta](https://github.com/infoma-tech/ruta) design system. Storage is built in (one SQLite file per account), so there is no external database to run. It starts as a single pod in Kubernetes and is designed to grow by spreading accounts over more pods.

Status: early. It receives, stores and sends mail, serves IMAP and has a web interface, but it has not been tried with other mail servers on the internet yet. JMAP and the Helm chart come next.

- [Architecture](docs/architecture.md)
- [MVP and milestones](docs/mvp.md)
- [M0 spikes](docs/spikes.md)

## Try it

```yaml
# holub.yaml
hostname: mx.example.org
publicIPs: [192.0.2.1]
dataDir: ./data
smtp:
  listen: ":2525"   # :25 in production
tls: {cert: tls.crt, key: tls.key}   # without it, mail programs cannot log in
http:
  listen: ":8080"   # behind an ingress with TLS
# also: submission.listen ":465", submission.startTLS ":587", imap.listen ":993"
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

Then open http://localhost:8080. Browsers keep the login only over HTTPS or on `localhost`. Mail programs get passwords of their own under Settings.

`make check` runs the formatter, vet and tests, and checks that the generated templates are up to date.

## License

MIT.
