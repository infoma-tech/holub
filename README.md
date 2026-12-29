# interceptor

A self-hosted mail server in one Go binary: direct SMTP delivery, IMAP for ordinary mail clients, JMAP, and a modern web interface built with [templ](https://templ.guide), [Datastar](https://data-star.dev) and the [ruta](https://github.com/infoma-tech/ruta) design system. Storage is built in (one SQLite file per account), so there is no external database to run. It starts as a single pod in Kubernetes and is designed to grow by spreading accounts over more pods.

Status: early. The spikes of M0 are done; the server itself is not written yet.

- [Architecture](docs/architecture.md)
- [MVP and milestones](docs/mvp.md)
- [M0 spikes](docs/spikes.md)

## License

MIT.
