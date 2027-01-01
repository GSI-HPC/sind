---
weight: 75
title: "Video Tour"
description: "Short videos that show what sind is for and what it can do"
toc: true
---

The tour is a high-level overview of sind: one video about the idea, then eight short parts that show sind at work. It is not a tutorial. The links below each part lead to the pages with the details.

Every terminal and every web page in the videos comes from a real run, unless the text of the part says otherwise. Sindy, who presents them, is a virtual presenter with an AI-generated voice.

## Overview

What sind is for: why tests do not belong on a production cluster, and what a node, a cluster, the mesh and a realm are.

{{< video "tour" >}}

More: [Introduction]({{< relref "introduction" >}}), [Related Tools]({{< relref "introduction/related-tools" >}}), [Design Overview]({{< relref "architecture/overview" >}})

## 1. Your first cluster {#part-1}

Install sind, create a cluster from one file, run jobs on it, and delete it again.

{{< video "tour-1-first-cluster" >}}

More: [Installation]({{< relref "getting-started/installation" >}}), [Quickstart]({{< relref "getting-started/quickstart" >}}), [Cluster Lifecycle]({{< relref "usage/cluster-lifecycle" >}})

## 2. Reach your nodes {#part-2}

Log in with `sind ssh` or your own `ssh`, forward a port, use the names of the nodes on your host, and name many nodes at once.

{{< video "tour-2-reach-your-nodes" >}}

More: [Node Access]({{< relref "usage/node-access" >}}), [Node Arguments]({{< relref "usage/node-arguments" >}}), [Networking]({{< relref "architecture/networking" >}})

## 3. Break things {#part-3}

Freeze a worker, read its logs, and cut the power of a controller whose backup takes over.

{{< video "tour-3-break-things" >}}

More: [Power Control]({{< relref "usage/power-control" >}}), [Diagnostics]({{< relref "usage/diagnostics" >}}), [Controller Failover]({{< relref "guides/controller-failover" >}})

## 4. Slurm services {#part-4}

Job accounting, users, the REST API, MPI and monitoring. The REST API and MPI scenes are typed in, not recorded.

{{< video "tour-4-slurm-services" >}}

More: [Users and Identity]({{< relref "guides/users" >}}), [REST API]({{< relref "guides/rest-api" >}}), [Running MPI Jobs]({{< relref "guides/mpi-jobs" >}}), [Monitoring]({{< relref "guides/monitoring" >}})

## 5. Your own setup {#part-5}

Choose the Slurm version, add your own configuration, grow a running cluster, and test your configuration management on bare nodes.

{{< video "tour-5-your-own-setup" >}}

More: [Cluster Configuration]({{< relref "configuration/cluster-config" >}}), [Worker Management]({{< relref "usage/worker-management" >}}), [Unmanaged Cluster]({{< relref "guides/unmanaged-cluster" >}}), [Using CVMFS]({{< relref "guides/cvmfs" >}})

## 6. The web UI {#part-6}

See what needs you, act on nodes, find out why a command failed, and jump to any page. The terminal with the reboot is typed in, not recorded.

{{< video "tour-6-web-ui" >}}

More: [Web UI]({{< relref "web-ui" >}})

## 7. Automate {#part-7}

Create clusters in GitHub Actions, keep parallel jobs apart with realms, connect a kind cluster, and read the progress with a script. The JSON lines are shortened to two of their keys.

{{< video "tour-7-automate" >}}

More: [CI/CD]({{< relref "guides/ci-cd" >}}), [Realms]({{< relref "configuration/realms" >}}), [Connecting kind]({{< relref "guides/kind" >}}), [Progress Display]({{< relref "usage/progress" >}})

## 8. With an AI assistant {#part-8}

An assistant creates a cluster to answer a question. The chat is an example, not a recording.

{{< video "tour-8-ai-assistant" >}}

More: [MCP Integration]({{< relref "guides/mcp" >}})
