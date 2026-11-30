// ALSA sequencer queries for Probe; included only by alsaseq.go's cgo preamble.
// static: definitions in a header, so the package needs no .c file

#ifndef PORTWATCH_ALSASEQ_H
#define PORTWATCH_ALSASEQ_H

#include <alsa/asoundlib.h>

// 1: exists (name copied), 0: no such port, <0: error
static int pw_port_name(snd_seq_t *seq, int client, int port, char *name,
                        size_t n) {
  snd_seq_port_info_t *pi;
  snd_seq_port_info_alloca(&pi);
  int err = snd_seq_get_any_port_info(seq, client, port, pi);
  if (err == -ENOENT || err == -ENXIO)
    return 0; // no such port; no such client
  if (err < 0)
    return err;
  snprintf(name, n, "%s", snd_seq_port_info_get_name(pi));
  return 1;
}

// the ports subscribed to client:port, with the id ALSA recorded for each one's
// client (the thread that opened it). type SND_SEQ_QUERY_SUBS_WRITE: senders
// into the port, READ: receivers from it. returns how many (at most max), or <0
static int pw_subscribers(snd_seq_t *seq, int client, int port, int type,
                          int *addrs, int *pids, int max) {
  snd_seq_query_subscribe_t *q;
  snd_seq_client_info_t *ci;
  snd_seq_query_subscribe_alloca(&q);
  snd_seq_client_info_alloca(&ci);
  snd_seq_addr_t root = {.client = client, .port = port};
  snd_seq_query_subscribe_set_root(q, &root);
  snd_seq_query_subscribe_set_type(q, type);
  snd_seq_query_subscribe_set_index(q, 0);
  int n = 0, err;
  while (n < max && (err = snd_seq_query_port_subscribers(seq, q)) >= 0) {
    const snd_seq_addr_t *a = snd_seq_query_subscribe_get_addr(q);
    addrs[n] = a->client << 8 | a->port;
    pids[n] = snd_seq_get_any_client_info(seq, a->client, ci) >= 0
                  ? snd_seq_client_info_get_pid(ci)
                  : -1;
    n++;
    snd_seq_query_subscribe_set_index(q,
                                      snd_seq_query_subscribe_get_index(q) + 1);
  }
  if (n < max && err != -ENOENT)
    return err;
  return n;
}

#endif
