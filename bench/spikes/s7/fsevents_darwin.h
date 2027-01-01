#include <stddef.h>
#include <stdint.h>

struct s7stream;

struct s7stream *s7open(const char *roots, uint64_t since, double latency, uint32_t flags, uintptr_t h, struct s7stream *share);
void s7flush(struct s7stream *s);
uint64_t s7latest(struct s7stream *s);
void s7close(struct s7stream *s);
uint64_t s7current(void);
int s7uuid(const char *path, char *out, size_t size);
