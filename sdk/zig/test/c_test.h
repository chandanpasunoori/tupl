/* What the Zig tests reach in C: the fake server and the conformance helper. */
#include "fakeserver.h"
#include "helper.h"

#include <stdint.h>

/* The C client's parser of RFC 3339 times, from sdk/c/src/internal.h (which
 * needs C's include path). */
bool tupl__parse_time(const char *s, int64_t *us);
