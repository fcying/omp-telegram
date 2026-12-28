# smoke-omp runs only compatibility tests. A passing parent can hide skipped
# children, while packages without matching tests are normal in ./....
{ print }
/^[[:space:]]*--- SKIP: / { skipped = 1 }
/^--- PASS: TestRealOMP[^/[:space:]]*Compatibility / { passed++ }
END {
    if (skipped) {
        print "OMP compatibility failed: a test or subtest was skipped" > "/dev/stderr"
        exit 1
    }
    if (!passed) {
        print "OMP compatibility failed: no top-level compatibility test passed" > "/dev/stderr"
        exit 1
    }
}
