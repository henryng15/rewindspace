#include <stdint.h>

struct rws_stream;

// rws_open starts one stream over n paths on its own serial dispatch queue and
// passes every event to rwsEvent with h. It returns NULL on failure.
struct rws_stream *rws_open(char **paths, int n, double latency, uintptr_t h);

// rws_close stops the stream. rwsEvent is not running and is not called again
// once it returns.
void rws_close(struct rws_stream *s);
