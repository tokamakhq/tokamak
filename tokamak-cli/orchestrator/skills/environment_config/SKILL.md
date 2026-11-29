# Environment & Configuration

## .env Setup
- Create `.env.example` with ALL required variables and documentation
- .env MUST be in .gitignore (NEVER committed)
- .env.example IS committed (no real values, just structure)
- Group variables by service with comments:

```
# Database
DATABASE_URL=postgresql://user:pass@localhost:5432/mydb

# Auth
NEXTAUTH_SECRET=generate-with-openssl-rand-base64-32
NEXTAUTH_URL=http://localhost:3000

# External APIs
STRIPE_SECRET_KEY=sk_test_...
STRIPE_WEBHOOK_SECRET=whsec_...
```

## Config Validation at Startup
Validate ALL required env vars BEFORE the app starts. Fail fast with a clear message:

**Node.js/TypeScript (with zod):**
```typescript
const envSchema = z.object({
  DATABASE_URL: z.string().url(),
  NODE_ENV: z.enum(["development", "production", "test"]),
  PORT: z.coerce.number().default(3000),
});
const env = envSchema.parse(process.env);
```

**Python (with pydantic):**
```python
class Settings(BaseSettings):
    database_url: str
    secret_key: str
    debug: bool = False
    class Config:
        env_file = ".env"
```

**Go:**
```go
type Config struct {
    DatabaseURL string `env:"DATABASE_URL,required"`
    Port        int    `env:"PORT" envDefault:"8080"`
}
```

## Environment-Specific Settings
- **Development**: verbose logging, debug mode, local DB, mock external services
- **Staging**: production-like, real integrations, test data
- **Production**: minimal logging, error tracking (Sentry), real secrets

Use NODE_ENV / APP_ENV / GIN_MODE to switch behavior. Never use if/else chains —
use config objects keyed by environment.

## Feature Flags
For gradual rollouts or A/B testing:
- Use environment variables for simple on/off toggles: `FEATURE_NEW_CHECKOUT=true`
- Use a feature flag service (LaunchDarkly, Unleash, PostHog) for complex rules
- Always provide a default (feature OFF) when the flag is missing
- Clean up old flags — remove code paths for retired features

## Docker Environment
- Use docker-compose.yml environment section for development
- Use Docker secrets or Kubernetes secrets for production
- Never bake secrets into Docker images
- Use multi-stage builds to keep production images small

## What NOT to Do
- Never hardcode URLs, ports, API keys, or file paths
- Never use process.env directly throughout the codebase — validate once, export typed config
- Never commit .env files (even for "development" — use .env.example)
- Never log environment variables at startup (they may contain secrets)
- Never use different config loading mechanisms in different parts of the app
