# Holub

A self-hosted mail server in one Go binary: direct SMTP delivery, IMAP for ordinary mail clients, JMAP, and a modern web interface built with [templ](https://templ.guide), [Datastar](https://data-star.dev) and the [ruta](https://github.com/infoma-tech/ruta) design system. Storage is built in (one SQLite file per account), so there is no external database to run. It starts as a single pod in Kubernetes and is designed to grow by spreading accounts over more pods.

Status: early. It receives, stores and sends mail and serves IMAP, but it has not been tried with other mail servers on the internet yet. The web interface comes next.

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
# also: submission.listen ":465", submission.startTLS ":587", imap.listen ":993", http.listen ":8080"
```

```sh
go build ./cmd/holub
./holub -config holub.yaml admin domain add example.org
./holub -config holub.yaml admin account add ann@example.org
./holub -config holub.yaml admin password add ann@example.org laptop
./holub -config holub.yaml dns example.org
./holub -config holub.yaml serve
```

`make check` runs the formatter, vet and tests.

## License

MIT.
