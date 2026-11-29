# API Design Conventions

## REST Endpoint Naming
- Use nouns, not verbs: `/users` not `/getUsers`
- Use plural: `/users`, `/orders`, `/products`
- Nest for relationships: `/users/:id/orders`
- Use kebab-case for multi-word: `/order-items` not `/orderItems`
- Max 2 levels of nesting — beyond that, use query params or separate endpoints

## HTTP Methods
- GET: read (idempotent, no body)
- POST: create (returns 201 + Location header)
- PUT: full replace (idempotent)
- PATCH: partial update (send only changed fields)
- DELETE: remove (idempotent, returns 204)

## Response Shape (Consistent Envelope)
```
Success: { "data": <payload>, "meta": { "page": 1, "total": 42 } }
Error:   { "error": { "code": "NOT_FOUND", "message": "User not found" } }
```
- Always use the same envelope — never mix shapes
- Include request_id in error responses for debugging

## Status Codes
- 200: OK (GET, PUT, PATCH success)
- 201: Created (POST success — include Location header)
- 204: No Content (DELETE success)
- 400: Bad Request (validation failure — include field errors)
- 401: Unauthorized (no/invalid token)
- 403: Forbidden (valid token, no permission)
- 404: Not Found
- 409: Conflict (duplicate resource)
- 422: Unprocessable Entity (valid syntax, invalid semantics)
- 429: Too Many Requests (rate limited — include Retry-After header)
- 500: Internal Server Error (never expose internals)

## Pagination
- Use cursor-based for large/real-time datasets: `?cursor=abc&limit=20`
- Use offset-based for small/static datasets: `?page=1&per_page=20`
- Always return total count and next cursor/page in meta
- Default limit: 20, max limit: 100

## Filtering & Sorting
- Filter via query params: `?status=active&role=admin`
- Sort: `?sort=created_at&order=desc`
- Search: `?q=search+term`

## Versioning
- Prefer URL path versioning: `/api/v1/users`
- Only version when breaking changes are unavoidable
- Document deprecation timeline when introducing new versions

## Request Validation
- Validate all inputs at the handler level before touching business logic
- Return 400 with field-level errors:
  ```json
  { "error": { "code": "VALIDATION_ERROR", "details": [
    { "field": "email", "message": "Invalid email format" }
  ]}}
  ```
- Use a validation library (zod, joi, pydantic, go-playground/validator)

## Authentication
- Use Bearer tokens in Authorization header (not query params, not cookies for APIs)
- Return 401 for missing/expired tokens
- Return 403 for valid tokens without permission
- Include token refresh endpoint for JWT-based auth
