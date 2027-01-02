---
weight: 120
title: "Quickstart"
description: "Create your first Slurm cluster in minutes"
toc: true
---

<!-- Keep in sync with TestQuickstart in cmd/sind/quickstart_test.go -->

{{< tour-link 1 >}}

Install sind first (see [Installation]({{< relref "/getting-started/installation" >}})), and run `sind doctor` to check your machine.

## Create a cluster

Make a directory for the job scripts and the output of your jobs. The cluster shares it with your machine, so use a directory of its own, not your home directory:

```bash
mkdir sind-demo && cd sind-demo
```

The simplest command creates a cluster named `default` with one controller and one worker:

{{< ways >}}
{{< cli >}}

```bash
sind create cluster --data .
```

`--data .` mounts the working directory at `/data` in every node. Without it, `/data` is a Docker volume, and no node can write to your files.

{{< /cli >}}
{{< ui >}}

1. Start the web UI, and open the URL that it prints in your browser:

   ```bash
   sind ui
   ```

2. Press **New cluster…**. The New cluster page proposes a free name, such as `hpc`, and starts from **Quick test**: a controller and two workers. Set the name to `default` and set **workers** to 1.
3. Under **Your files**, press **Change…**, select **Host directory** and set **Directory** to the full path of your `sind-demo` directory, such as `~/sind-demo`, where the steps below write the job script. Otherwise `/data` is a Docker volume.
4. Press **Create default** when the status at the top of the plan says `Ready`.

{{< uishot "new-cluster" >}}

The **Runs** block of the plan shows the command that it starts. sind ui also saves the config of the cluster, so you can run the same command from a terminal.

{{< /ui >}}
{{< /ways >}}

This is equivalent to using this configuration:

```yaml
kind: Cluster
name: default
nodes:
  - role: controller
  - role: worker
```

sind will:

1. Set up mesh infrastructure (network, DNS, SSH) if not already present
2. Create a cluster network and volumes
3. Generate munge keys and Slurm configuration
4. Start all node containers
5. Wait for all nodes to become ready

On a terminal, sind shows its progress while it works and leaves a line for each step it finished; where standard error is not a terminal, it prints nothing on success. See [Progress Display]({{< relref "/usage/progress" >}}). On a host that had neither the mesh nor the node image, the first cluster ends like this:

```text
$ sind create cluster --data .
✓ mesh  12s  4 ok  426 MiB at 35.5 MiB/s
✓ preflight  1.4s
✓ nodes  5.8s  2 ok
✓ mesh registration  0.3s
✓ slurm  4.6s  2 ok
```

## Check cluster status

{{< ways >}}
{{< cli >}}

```bash
sind get clusters
```

{{< /cli >}}
{{< ui >}}

Open **Clusters** in the rail, then the cluster. **Ready for jobs** at the top of the **Summary** tab says whether the cluster can run a job now, and gives the commands to submit one. Below it, the tab shows each node and its services, such as munge, sshd and slurmctld.

{{< uishot "cluster" >}}

The rest of this section shows the same with `sind get`.

{{< /ui >}}
{{< /ways >}}

```
NAME     NODES (S/C/D/A/W)  SLURM    STATUS
default  2 (0/1/0/0/1)      26.11.2  running
```

`NODES` is the total, then the number of submitter, controller, db, api and worker nodes.

View individual nodes:

```bash
sind get nodes
```

```
CONTAINER                CLUSTER  ROLE        FQDN                          IP          STATUS
sind-default-controller  default  controller  controller.default.sind.sind  172.19.0.2  running
sind-default-worker-0    default  worker      worker-0.default.sind.sind    172.19.0.3  running
```

For detailed health information:

```bash
sind get cluster
```

## Run Slurm commands

Open an interactive shell on the controller (or submitter, if configured):

```bash
sind enter
```

Or run one-shot commands without an interactive session:

```bash
sind exec -- sinfo
sind exec -- srun hostname
```

### Submit a batch job

Create a batch script in your working directory:

```bash
cat > job.sh << 'EOF'
#!/bin/bash
#SBATCH --job-name=hello
echo "Hello from $(hostname)"
sleep 30
EOF
```

Submit and monitor:

```bash
sind exec -- sbatch job.sh
```

```
Submitted batch job <JOBID>
```

Check the job queue:

```bash
sind exec -- squeue
```

View the output after the job completes:

```bash
cat slurm-<JOBID>.out
```

```
Hello from worker-0
```

`--data .` mounted your working directory as `/data` in all nodes, so the nodes read the batch script from it and the output file is on your machine.

## SSH into a node

{{< ways >}}
{{< cli >}}

```bash
sind ssh controller
sind ssh worker-0
```

{{< /cli >}}
{{< ui >}}

The web UI has no terminal. Open the cluster, then the **Connect** tab, and press **Copy** next to the command for the node. Run it in your terminal.

{{< uishot "cluster-connect" >}}

{{< /ui >}}
{{< /ways >}}

## Scale up

Add more workers to the running cluster:

{{< ways >}}
{{< cli >}}

```bash
sind create worker --count 3
```

{{< /cli >}}
{{< ui >}}

On the page of the cluster, press **Add workers…**, set **How many** to 3, and press **Add 3 workers**.

{{< uishot "dialog-create-worker" >}}

{{< /ui >}}
{{< /ways >}}

## Tear down

Delete the cluster:

{{< ways >}}
{{< cli >}}

```bash
sind delete cluster default
```

{{< /cli >}}
{{< ui >}}

On the page of the cluster, press **Delete cluster…**. Type the name of the cluster to confirm, and press **Delete cluster default**.

{{< uishot "dialog-delete-cluster" >}}

{{< /ui >}}
{{< /ways >}}

Or delete all clusters at once:

```bash
sind delete cluster --all
```

When the last cluster is deleted, sind automatically cleans up the shared mesh infrastructure.

If you keep a cluster, it is stopped after a reboot of your machine. See [Power on]({{< relref "/usage/power-control#power-on" >}}) to start it again.

## Going further

### Named clusters with custom configuration

Pipe a configuration directly into `sind create cluster --config -`:

```bash
sind create cluster --config - << 'EOF'
kind: Cluster
name: dev
defaults:
  cpus: 2
  memory: 1g
nodes:
  - controller
  - submitter
  - worker: 3
EOF
```

Or use a configuration file:

```bash
sind create cluster --config cluster.yaml
```

Multiple clusters can run side by side: each gets its own network, volumes and DNS namespace.

## Next steps

- [Web UI]({{< relref "/web-ui" >}}): watch and change your clusters in the browser
- [Node Access]({{< relref "/usage/node-access" >}}): shells, commands, SSH and your files
- [Running MPI Jobs]({{< relref "/guides/mpi-jobs" >}}): compile and run a program on several nodes
- [Official images]({{< relref "/container-images/building-images#official-images" >}}): choose the Slurm version
- [Cluster Configuration]({{< relref "/configuration/cluster-config" >}}): all options of the config file
- [Troubleshooting]({{< relref "/troubleshooting" >}}): when something fails
