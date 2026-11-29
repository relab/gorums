# Benchmarking Gorums

The repository includes a program that can be used to benchmark different call types and options.
The program is compiled from `benchkit/cmd/benchmark`, and uses the `benchkit/benchmark` package.
Using the `benchmark` program, it is possible to run benchmarks on both local and remote servers.

## Usage

To compile the benchmark program, run:

```shell
just benchmark
```

By default, the program runs all of the built-in benchmarks on local servers.
The following command-line flags can be used to change various parameters of the benchmarks:

```text
Usage of benchkit/cmd/benchmark/benchmark:
  -benchmarks regexp
      A regexp matching the benchmarks to run. (default '.*')
  -concurrent int
      Number of goroutines that can make calls concurrently. (default 1)
  -config-size int
      Size of the configuration to use. If < 1, all nodes will be used. (default 4)
  -cpuprofile file
      A file to write cpu profile to.
  -list
      List all available benchmarks
  -max-async int
      Maximum number of async calls that can be in flight at once. (default 1000)
  -memprofile file
      A file to write memory profile to.
  -payload int
      Size of the payload in request and response messages (in bytes).
  -quorum-size int
      Number of replies to wait for before completing a quorum call.
  -recv-queue uint
      The receive queue size of the client and the server; must be positive. (default 4096)
  -remotes list
      A comma separated list of remote addresses to connect to.
  -send-queue uint
      The per-node send queue size of the client and the server; must be positive. (default 4096)
  -server address
      Run a benchmark server on given address.
  -server-stats
      Show server statistics separately
  -time duration
      The duration of each benchmark. (default "1s")
  -trace file
      A file to write trace to.
  -warmup duration
      Warmup duration. (default "100ms")
```

By default, the `benchkit/cmd/benchmark` program starts internal servers to perform benchmarks locally.
To run the benchmarks with remote servers, the `--remotes` flag must be used.

### Go benchmark targets

`benchmark.SetupTarget` prepares a target for local or coordinator runs and returns a cleanup function.
A local target stores its peers as a `[]*benchkit.Peer` in `Target.Symmetric`.
The local run offers both traditional and symmetric benchmarks and uses the first peer's outbound configuration for traditional benchmarks when `Target.Config` is nil.
A coordinator target stores its configuration in `Target.Config` and offers the traditional benchmarks.
In distributed mode, each peer runs the symmetric benchmarks through `benchmark.Workload`.

### Remote benchmarks with ansible

In the `scripts/` folder, we provide some simple ansible scripts that can be used to run benchmarks on remote servers.
To use the scripts, an [inventory](https://docs.ansible.com/ansible/latest/user_guide/intro_inventory.html) file must be created.
The ansible script expects two groups, "client" and "servers."
Below is an example inventory file:

```ini
[client]
client.example.com

[servers]
server1.example.com
server2.example.com
server3.example.com
```

To copy the benchmark binary to the remote servers, run the `deploy.yml` ansible script as follows

```sh
ansible-playbook -i [your inventory file] deploy.yml
```

(remember to build it using `just benchmark` first).

The `benchmark.sh` script runs the appropriate ansible-playbook command and parses the output.
Hence, to run `benchmark.sh`:

```sh
cd scripts/
./benchmark.sh [your inventory file] [arguments to benchmark]
```

For example:

```sh
./benchmark.sh ./hosts --benchmarks 'QC'
```
