# Testing Guidelines

## When to Write Tests
- If the project has an existing test framework, write tests for your feature
- If acceptance criteria mention tests, write them
- Match the existing test style, patterns, and file locations

**When testing adds value vs. when to skip:**
- Task involves business logic, data transformations, or algorithmic work → tests add value
- Task is docs-only, config changes, or simple UI wiring → tests likely unnecessary unless acceptance criteria specifically require them
- Pre-existing test failures: report them as findings but don't fix tests unrelated to your task

## Discovering the Test Framework
- Node.js: check `package.json` for jest, vitest, mocha, bun test
- Python: check for `pytest.ini`, `pyproject.toml` [tool.pytest], `conftest.py`
- Go: built-in `go test` — test files end with `_test.go`
- Rust: built-in `cargo test` — tests in `#[cfg(test)]` modules

## Test Structure — Arrange/Act/Assert

```
test("returns user by ID", () => {
  // Arrange — set up test data
  const user = createTestUser({ id: "123", name: "Alice" });
  await db.insert(user);

  // Act — call the function under test
  const result = await getUserById("123");

  // Assert — verify the result
  expect(result.name).toBe("Alice");
});
```

## What to Mock vs NOT Mock

**Mock these** (external dependencies you don't control):
- External API calls (HTTP, gRPC)
- Time (`Date.now()`, system clock)
- Randomness (`Math.random()`, UUIDs)
- File system in unit tests
- Database in unit tests (but NOT in integration tests)

**Do NOT mock** (your own code):
- Internal functions, services, or utilities
- Pure functions with no side effects
- The thing you're testing

## Edge Case Checklist
- `null` / `undefined` / empty string as input
- Empty array / empty object
- Boundary values (0, -1, MAX_INT, empty, exactly at limit)
- Error paths (network failure, invalid input, missing permissions)
- Concurrent access if applicable

## When Tests Fail That You Didn't Change
1. Read the error — understand what the test expects
2. Check if your changes broke a contract (renamed export, changed return type, removed field)
3. If your change legitimately requires the test to update → update the test
4. If the test was already failing before your change → report it in your output, do NOT fix it
5. If unclear → report in your output and let the validator decide

## Running Tests
- Run the full test suite before finishing
- Report test results (pass count, fail count) in your output
- If a test takes > 30 seconds, note it — it may indicate a problem

## What NOT to Do
- Do not write tests if no test framework exists (unless your task is to set one up)
- Do not modify existing tests unless your changes require it
- Do not skip or disable failing tests — fix the underlying issue
