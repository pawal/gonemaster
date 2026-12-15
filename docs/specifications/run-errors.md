# Run Errors

An error inside a testcase or a module ends that testcase or that module. The
run continues with the next testcase and the next module, and its result is
returned. Only a done run context ends the run early.

## Testcase Errors

The engine runs each testcase through one wrapper. When the testcase returns
an error, or panics, while the run context is not done:

1. The entries the testcase logged before the error are kept.
2. The run logs `TESTCASE_ERROR` in module `SYSTEM`.
3. When the testcase logged `TEST_CASE_START` and not `TEST_CASE_END`, the run
   logs `TEST_CASE_END` for it.
4. The module continues with its next testcase.

A panic in a goroutine of the testcase, a fan-out task included, counts as a
panic of the testcase.

| Argument | Type | Meaning |
|---|---|---|
| `testcase` | `string` | The testcase name from its `TEST_CASE_START` entry; empty when the testcase logged none. |
| `exception` | `string` | The error text; for a panic, `panic: ` and the panic value. |

The entry never contains a stack. The run hands the testcase name, the error
and, for a panic, the stack of the panicking goroutine to
`RunRequest.OnTestcaseError` when the caller sets it.

## Module Errors

When a module returns an error while the run context is not done, the run
logs `MODULE_ERROR` in module `SYSTEM` with `module` and `exception`, keeps the
entries of the module, and continues with the next module. When Basic01 does
not complete, it does not log `B01_CHILD_FOUND`, so the run ends after Basic
with `CANNOT_CONTINUE`.

## Done Context

When the run context is done, through a cancel or a deadline, the testcase or
module that sees the context error returns it and logs no `TESTCASE_ERROR` or
`MODULE_ERROR`. The run stops, and `Run` returns the entries logged so far
together with the context error.

## Levels And Score

| Tag | Module | Default level |
|---|---|---|
| `TESTCASE_ERROR` | `SYSTEM` | `ERROR` |
| `MODULE_ERROR` | `SYSTEM` | `ERROR` |

No scoring category contains module `SYSTEM`, so neither tag changes the
score; the grade comes from the testcases that completed. A result with
either tag is incomplete. The public result shows a notice above the grade.

## Callers

- The server stores a result with either tag as a succeeded job, and logs each
  testcase error at ERROR. A job that ends on its deadline or on a cancel is
  stored as `failed` or `canceled` with the entries logged so far, and has no
  score.
- The CLI prints the result and exits 2 when it contains either tag.
- The Nagios plugin reports UNKNOWN when the result contains either tag.

Source: `engine/test/internal/testcase/testcase.go`, `engine/engine.go`.
