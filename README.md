redis-sentinel-proxy
====================

Small command utility that:

* Given a redis sentinel server listening on `SENTINEL_PORT`, keeps asking it for the address of a master named `NAME`

* Proxies all tcp requests that it receives on `PORT` to that master

Usage:

`./redis-sentinel-proxy -listen IP:PORT -sentinel :SENTINEL_PORT -master NAME`

## Usage


### 1. Envioment variables or commandline arguments

Environment Variables     | Description                                       | Required | Default
------------------------- | ------------------------------------------------- | -------- | -----------------
LISTEN                    | IP and Port to bind the proxy to                  |          | :9999
SENTINEL                  | sentinel server and port to connect to, or list   |          | :26379
MASTER                    | master group name                                 |          | mymaster
USERNAME                  | username to authenticate with if using v6 acls    |          | -
PASSWORD                  | password to authenticate with to sentinel         |          | -
REDIS_PASSWORD            | password to authenticate with to redis if different from sentinel. The healthcheck and the POOL version check use it, and use PASSWORD when it is empty |          | -
DEBUG                     | debug output                                      |          | false
TIMEOUTMS                 | timeout for sentinel and master connections, must be greater than 0 |          | 2000
CHECKMS                   | poll time to check sentinel for master changes. 0 turns polling off and needs EVENTLISTENER. The proxy refuses to start on a negative value |          | 250
EVENTLISTENER             | subscribe to master changes from sentinal         |          | false
MAJORITY                  | switch only when most sentinels that answer agree on the master. Each sentinel counts once, by its run ID. Also asks up to 10 peer sentinels that most of the listed sentinels report. A switch-master event starts a recount instead of switching |          | false
MAXCONNS                  | maximum client connections, 0 for no limit. The proxy closes connections over the limit |          | 10000
SENTINELTLS               | connect to sentinels over TLS                     |          | false
SENTINELTLSCA             | CA file to verify sentinel certificates. Without it the proxy uses the system CA roots |          | -
SENTINELTLSCERT           | client certificate file, for sentinels that require one |          | -
SENTINELTLSKEY            | key file for SENTINELTLSCERT                      |          | -
SENTINELTLSSERVERNAME     | name to check sentinel certificates against, when they don't cover the address in SENTINEL |          | -
POOL                      | reuse master connections between clients when the master supports RESET. See Connection pooling below |          | false
REPLICALISTEN             | IP and port for read clients, which the proxy sends to replicas. Empty turns it off. See Replica reads below |          | -

Boolean settings take true or false. 1, 0, t and f also work, on/off and yes/no don't, and the proxy exits at startup on any other value.



### 2. Running the proxy

Edit `kubernetes/redis-sentinel-proxy-deployment.yaml`:

```bash
vim kubernetes/redis-sentinel-proxy-deployment.yaml
...
        args:
          - "-master"
          - "primary"
          - "-sentinel"
          - "redis-sentinel.$(NAMESPACE):26379" # change this to the sentinel address
```

Create `redis-sentinel-proxy-deployment` that uses `redis-sentinel-proxy`:

```bash
kubectl apply -f kubernetes/redis-sentinel-proxy-deployment.yaml
deployment "redis-sentinel-proxy" configured
```

Check if deployment is running: 

```bash
kubectl get pods
redis-sentinel-proxy-2064359825-s4n0k   1/1       Running   0          1d
```

Expose `redis-sentinel-proxy-deployment`:

```bash
kubectl apply -f kubernetes/redis-sentinel-proxy-service.yaml
```

## Connection pooling

With POOL=true the proxy keeps a master connection open when a client leaves and hands it to the next client, which then skips the connect to the master. Before a connection goes back to the pool, the proxy sends RESET and waits for the reply.

When the proxy finds a new master, including the first one at startup, it connects and reads `redis_version` from `INFO server`. Pooling turns on for that master only if the version is 6.2.0 or newer, since RESET first shipped in 6.2.0. Valkey reports `redis_version:7.2.4` and qualifies. The check logs in with USERNAME and REDIS_PASSWORD, or PASSWORD when REDIS_PASSWORD is empty. The healthcheck uses the same rule. An error reply such as NOAUTH or WRONGPASS, or an INFO reply without `redis_version`, turns pooling off for that master. If the master can't be reached, or its error reply starts with LOADING, BUSY, MASTERDOWN, TRYAGAIN or `ERR max number of clients reached`, the proxy tries again every 5 seconds. Each result goes to the log with a `[POOL]` prefix. Until the check passes, and on any master where it fails, every client gets its own master connection that closes when the client leaves, the same as with POOL off.

The pool keeps two idle connections ready. It opens them as soon as the check passes, and opens a replacement in the background each time a client takes one. On unix systems other than AIX, the proxy checks an idle connection before it hands it to a client, and checks every idle connection every 10 seconds. It closes any the server has dropped or sent data on. Other systems skip this check, so a client there can get a connection the server has already closed. The pool also closes connections idle for more than 60 seconds, oldest first, but always keeps two. Then it opens new ones to get back to two. When the master changes, the proxy closes every connection to the old master, idle or in use. MAXCONNS counts client connections only.

The proxy counts the commands each client sends and the replies the master returns. A master connection goes back to the pool only if the master had sent every reply by the time the client left. The proxy then sends RESET and waits up to TIMEOUTMS, counted from the moment the client left, for the answer. If that answer is `+RESET` and nothing follows it, the connection goes back to the pool. Any other reply, a push message, or running out of time makes the proxy close it. A client that stopped reading after the master had sent everything gets the same TIMEOUTMS to read the rest before the proxy drops it.

A client that leaves with replies still due ends its session the same way it would with POOL off. The proxy shuts down the write side of the master connection, so the master sees the client leave at once and closes the connection. Replies the master sends before then still reach the client if it keeps reading, and the proxy puts no time limit on them. A blocking command such as BLPOP stops when the master sees the client leave, as it does with POOL off. Valkey 8.1.13 and Redis 7.4.12 throw away replies they have not sent yet when they see a client leave. A client that shuts down its write side while a large reply is still on its way can lose the end of that reply, with or without POOL.

The proxy also ends the session the POOL off way, and never pools the master connection, when:

* the client sent SUBSCRIBE, PSUBSCRIBE, SSUBSCRIBE, UNSUBSCRIBE, PUNSUBSCRIBE, SUNSUBSCRIBE, MONITOR, SYNC, PSYNC, REPLCONF, CLIENT REPLY, CLIENT TRACKING or SCRIPT DEBUG
* the client sent an inline command, or anything other than a well-formed RESP array of bulk strings
* the client disconnected halfway through a command
* the master sent the client a RESP3 push message, such as a pub/sub message or a tracking invalidation
* the master sent a reply the proxy did not expect, such as a reply with no command, a RESP3 attribute or streamed type, or nesting deeper than 32 levels

CLIENT TRACKING and push messages keep a connection out of the pool because RESET leaves tracking state behind. On Valkey 8.1.13 and Redis 7.4.12, RESET turns tracking off, but the server still remembers which keys the connection read. A later client that turns tracking on over the same connection would get invalidations for the previous client's keys. One case still gets through. Another client can point its own tracking at this connection with CLIENT TRACKING ON REDIRECT. If no invalidation arrives before the session ends, the connection goes back to the pool, and a later client that switches it to RESP3 receives the other client's invalidations. In RESP2 a REDIRECT target only gets invalidations after it subscribes to `__redis__:invalidate`, and SUBSCRIBE already keeps it out of the pool.

A failed read or write on the master connection, or a master change, closes both connections at once.

On Valkey 8.1.13 and Redis 7.4.12, RESET sets the database back to 0. It clears the client name, watched keys, any open MULTI, CLIENT NO-EVICT and CLIENT NO-TOUCH. It also logs the connection out, so when the default user needs a password the next client gets NOAUTH until it sends AUTH. RESET keeps the CLIENT SETINFO lib-name and lib-ver values, and on Valkey the CLIENT CAPA setting. The connection also keeps its CLIENT ID.

## Replica reads

With REPLICALISTEN set, the proxy also listens on that address and sends each client there to a replica of the master. It gets the replicas from `SENTINEL REPLICAS`. A sentinel that answers REPLICAS with an error gets asked `SENTINEL SLAVES` instead. The proxy asks the sentinels in the order SENTINEL lists them and takes the first list it gets, with or without MAJORITY. It asks again every CHECKMS, or every second when CHECKMS is 0. When no sentinel answers, it keeps the replicas it has and logs the error.

A replica is healthy when its flags include none of s_down, o_down and disconnected, and its master-link-status is `ok`. A replica that has lost its link to the master counts as dead. The proxy logs each replica it adds or drops with a `[REPLICA]` prefix, along with the reason for a drop.

On every refresh the proxy looks up the address of each healthy replica again, all at the same time, and gives each lookup TIMEOUTMS. Sentinels that announce host names list replicas by name, and a replica that restarts can come back at a new address. When a name points to a new address, the proxy drops the replica, which closes every client connection to it, and adds it back at the new address. If a lookup fails, the proxy logs it and keeps the replica as it was. A newly listed replica whose name doesn't resolve gets added at a later refresh, once the lookup works.

Each new client goes to a healthy replica picked at random. If the proxy can't connect to it, it tries the other healthy replicas in random order. It also moves on if the proxy drops that replica while connecting to it. When there is no healthy replica, or none of them accept the connection, the client goes to the master, the same as a client on LISTEN. MAXCONNS counts clients on both addresses together.

When a replica turns unhealthy or drops off the list, the proxy closes every client connection to it. With POOL=true each replica gets its own pool, with the same version check, two idle connections and cleanup as the master pool. Its `[POOL]` log lines say Replica instead of Master. A replica older than 6.2.0 gets one connection per client.
