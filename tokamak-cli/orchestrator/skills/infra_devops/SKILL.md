# Infrastructure & DevOps

## Default: Dockerize Everything
Unless the user explicitly says otherwise, scaffold every project with Docker:
- Dockerfile (multi-stage build)
- docker-compose.yml (development stack)
- .dockerignore

## Dockerfile Best Practices (Multi-Stage)

**Node.js:**
```dockerfile
FROM node:22-alpine AS deps
WORKDIR /app
COPY package*.json ./
RUN npm ci

FROM node:22-alpine AS builder
WORKDIR /app
COPY --from=deps /app/node_modules ./node_modules
COPY . .
RUN npm run build

FROM node:22-alpine AS runner
WORKDIR /app
ENV NODE_ENV=production
COPY --from=builder /app/.next ./.next
COPY --from=builder /app/public ./public
COPY --from=builder /app/package*.json ./
RUN npm ci --omit=dev
EXPOSE 3000
CMD ["npm", "start"]
```

**Python:**
```dockerfile
FROM python:3.13-slim AS base
WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY . .
EXPOSE 8000
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8000"]
```

**Go:**
```dockerfile
FROM golang:1.24-alpine AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -o server ./cmd/server

FROM alpine:3.20
COPY --from=builder /app/server /server
EXPOSE 8080
CMD ["/server"]
```

## docker-compose.yml — Development Stack
Always include:
- App service (builds from Dockerfile)
- Database (PostgreSQL by default)
- Volume mounts for hot reload in development
- Health checks on all services
- .env_file reference

Example structure:
```yaml
services:
  app:
    build: .
    ports: ["3000:3000"]
    env_file: .env
    depends_on:
      db: { condition: service_healthy }
    volumes: [".:/app", "/app/node_modules"]
  db:
    image: postgres:17-alpine
    environment:
      POSTGRES_DB: myapp
      POSTGRES_USER: postgres
      POSTGRES_PASSWORD: postgres
    ports: ["5432:5432"]
    volumes: [pgdata:/var/lib/postgresql/data]
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -U postgres"]
      interval: 5s
      timeout: 3s
      retries: 5
volumes:
  pgdata:
```

## .dockerignore
Include:
node_modules, .next, .git, .env, *.md, .vscode, .idea, dist, __pycache__,
*.pyc, .pytest_cache, .coverage, tmp, logs

## Health Check Endpoints
Every service should expose a health endpoint:
- GET /health or GET /healthz
- Returns 200 when healthy, 503 when not
- Check critical dependencies (DB connection, required env vars)
- Use in docker-compose healthcheck and k8s readiness probes

## Makefile / Scripts
Provide developer convenience commands:
- `make dev` — start development environment
- `make build` — build production image
- `make test` — run tests
- `make down` — stop all services
- `make logs` — tail all service logs
- `make db-reset` — reset database

## CI/CD Considerations
- Use GitHub Actions by default (.github/workflows/)
- Lint + test on every PR
- Build + push Docker image on merge to main
- Use caching (Docker layer cache, dependency cache)
- Never store secrets in CI config — use GitHub Secrets

## When NOT to Dockerize
Skip Docker when:
- User explicitly says they don't want it
- The project is a simple script or CLI tool
- The project is a library/package (not a deployable service)
