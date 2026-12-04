# Headers only: no configured build tree is needed.
.DEFAULT_GOAL := all
CC ?= cc
CFLAGS ?= -O2 -g -Wall -Wextra
DEPFLAGS = -MMD -MP
INCLUDES := -I$(abspath ../..)

.PHONY: all clean
all: worker-snapshot
worker-snapshot: worker-snapshot.c
	$(CC) $(CPPFLAGS) $(DEPFLAGS) $(CFLAGS) $(INCLUDES) $< $(LDFLAGS) -o $@
clean:
	rm -f worker-snapshot worker-snapshot.d

-include worker-snapshot.d
