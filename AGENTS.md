# AGENTS.md

## Project Overview

`git-graph-service` is a lightweight, zero-dependency Go standard library service that renders a GitHub repository's branch and merge history as an SVG graph (`/graph/{owner}/{repo}.svg`).

## Development Guidelines

- **Keep it zero-dependency**: Prefer Go standard library solutions in `main.go`; do not introduce third-party modules unless explicitly requested.
- **Verify locally before pushing**:
  - Format: `gofmt -w .`
  - Static check: `go vet ./...`
  - Tests: `go test -v ./...`
  - Offline fixture smoke test: `GRAPH_FIXTURE=fixture_commits.json go run .`

## Pull Request Review Workflow

Sourcery reviews pull requests in this repository. After opening or pushing to a pull request, wait for the `Sourcery review` check to finish, read its summary, and follow the `<agent_instructions>` in it. If no `Sourcery review` check appears within 5 minutes, carry on without it.
