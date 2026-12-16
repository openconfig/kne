packer {
  required_plugins {
    googlecompute = {
      version = "= 1.1.6"
      source  = "github.com/hashicorp/googlecompute"
    }
  }
}

variable "short_sha" {
  type = string
}

variable "branch_name" {
  type = string
}

variable "build_id" {
  type = string
}

variable "zone" {
  type    = string
  default = "us-central1-b"
}

source "googlecompute" "kne-image" {
  project_id          = "gep-kne"
  source_image_family = "debian-12"
  disk_size           = 50
  disk_type           = "pd-ssd"
  image_name          = "kne-external-${var.build_id}"
  image_family        = "kne-external-untested"
  image_labels = {
    "kne_gh_commit_sha" : "${var.short_sha}",
    "kne_gh_branch_name" : "${var.branch_name}",
    "cloud_build_id" : "${var.build_id}",
  }
  image_description     = "Debian based linux VM image with KNE and all external dependencies installed."
  ssh_username          = "user"
  machine_type          = "e2-medium"
  zone                  = "${var.zone}"
  service_account_email = "packer@gep-kne.iam.gserviceaccount.com"
  use_internal_ip       = true
  scopes                = ["https://www.googleapis.com/auth/cloud-platform"]
  state_timeout         = "15m"
}

build {
  name    = "kne-builder"
  sources = ["sources.googlecompute.kne-image"]

  provisioner "shell" {
    inline = [
      "echo Installing golang...",
      "curl -O https://dl.google.com/go/go1.26.5.linux-amd64.tar.gz",
      "sudo rm -rf /usr/local/go && sudo tar -C /usr/local -xzf go1.26.5.linux-amd64.tar.gz",
      "rm go1.26.5.linux-amd64.tar.gz",
      "echo 'export PATH=$PATH:/usr/local/go/bin' >> ~/.bashrc",
      "echo 'export PATH=$PATH:$(go env GOPATH)/bin' >> ~/.bashrc",
      "/usr/local/go/bin/go version",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Installing libpcap-dev...",
      "sudo apt-get update",
      "sudo apt-get install libpcap-dev -y",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Installing docker...",
      "sudo apt-get update",
      "sudo apt-get install apt-transport-https ca-certificates curl gnupg lsb-release -y",
      "curl -fsSL https://download.docker.com/linux/debian/gpg | sudo gpg --dearmor -o /usr/share/keyrings/docker-archive-keyring.gpg",
      "echo \"deb [arch=$(dpkg --print-architecture) signed-by=/usr/share/keyrings/docker-archive-keyring.gpg] https://download.docker.com/linux/debian $(lsb_release -cs) stable\" | sudo tee /etc/apt/sources.list.d/docker.list > /dev/null",
      "sudo apt-get update",
      "sudo apt-get install docker-ce docker-ce-cli containerd.io build-essential -y",
      "sudo usermod -aG docker $USER",
      "sudo docker version",
      "sudo apt-get install openvswitch-switch-dpdk -y",   # install openvswitch for cisco containers
      "echo \"fs.inotify.max_user_instances=128000\" | sudo tee -a /etc/sysctl.conf", # configure inotify for cisco xrd containers
      "echo \"fs.inotify.max_user_watches=25600000\" | sudo tee -a /etc/sysctl.conf", # configure inotify for cisco xrd containers
      "echo \"fs.inotify.max_queued_events=13107200\" | sudo tee -a /etc/sysctl.conf", # configure inotify for cisco xrd containers
      "echo \"kernel.pid_max=1048575\" | sudo tee -a /etc/sysctl.conf",              # configure pid_max for cisco 8000e containers
      "echo \"br_netfilter\" | sudo tee -a /etc/modules-load.d/br_netfilter.conf",   # ensure br_netfilter module is loaded instead of relying on docker-ce (https://github.com/moby/moby/issues/48948)
      "sudo sysctl -p",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Installing kubectl...",
      "curl -fsSL https://pkgs.k8s.io/core:/stable:/v1.36/deb/Release.key | sudo gpg --dearmor -o /etc/apt/keyrings/kubernetes-apt-keyring.gpg",
      "echo \"deb [signed-by=/etc/apt/keyrings/kubernetes-apt-keyring.gpg] https://pkgs.k8s.io/core:/stable:/v1.36/deb/ /\" | sudo tee /etc/apt/sources.list.d/kubernetes.list",
      "sudo apt-get update",
      // kube-proxy requires conntrack to route traffic, and kubeadm v1.31+ enforces it in preflight checks
      "sudo apt-get install conntrack -y",
      "sudo apt-get install kubelet kubeadm kubectl -y",
      "kubectl version --client",
      "echo 'source <(kubectl completion bash)' >> ~/.bashrc",
      "echo 'alias k=kubectl' >> ~/.bashrc",
      "echo 'complete -o default -F __start_kubectl k' >> ~/.bashrc",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Installing golang license tool...",
      "/usr/local/go/bin/go install github.com/google/go-licenses@latest",
      "curl --create-dirs -o third_party/licenses/go-licenses/LICENSE https://raw.githubusercontent.com/google/go-licenses/master/LICENSE",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Installing multinode cluster dependencies...",
      "git clone https://github.com/flannel-io/flannel.git",
      "curl --create-dirs -o third_party/licenses/flannel/LICENSE https://raw.githubusercontent.com/flannel-io/flannel/master/LICENSE",
      "sudo modprobe br_netfilter",
      "echo tcp_bbr | sudo tee /etc/modules-load.d/tcp_bbr.conf", # load BBR at boot so the bridge and v6proxy can opt in per-socket
      "sudo modprobe tcp_bbr",
      "echo \"1\" > sudo tee /proc/sys/net/bridge/bridge-nf-call-iptables",
      "echo \"1\" > sudo tee /proc/sys/net/ipv4/ip_forward",
      "echo 'net.core.netdev_max_backlog = 10000\nnet.core.rmem_max = 16777216\nnet.core.wmem_max = 16777216\nnet.ipv4.neigh.default.gc_thresh1 = 8192\nnet.ipv4.neigh.default.gc_thresh2 = 32768\nnet.ipv4.neigh.default.gc_thresh3 = 65536\nnet.ipv6.neigh.default.gc_thresh1 = 8192\nnet.ipv6.neigh.default.gc_thresh2 = 32768\nnet.ipv6.neigh.default.gc_thresh3 = 65536' | sudo tee /etc/sysctl.d/99-kne.conf",
      "sudo sysctl --system",
      "sudo sysctl -p",
      "sudo mkdir -p /etc/systemd/network /etc/udev/rules.d",
      "printf '[Match]\\nName=mnvh-* mnvx-* vnm-*\\n\\n[Link]\\nUnmanaged=yes\\n' | sudo tee /etc/systemd/network/10-kne-unmanaged.network > /dev/null",
      // Debian 12 ships systemd v252 (ID_NET_MANAGED_BY requires v255+), so override the stock
      // rules in /etc/udev/rules.d to jump to each file's end label for meshnet interfaces.
      "{ printf 'SUBSYSTEM==\"net\", KERNEL==\"mnvh-*|mnvx-*|vnm-*\", GOTO=\"net_setup_link_end\"\\n'; cat /lib/udev/rules.d/80-net-setup-link.rules; } | sudo tee /etc/udev/rules.d/80-net-setup-link.rules > /dev/null",
      "{ printf 'SUBSYSTEM==\"net\", KERNEL==\"mnvh-*|mnvx-*|vnm-*\", GOTO=\"systemd_end\"\\n'; cat /lib/udev/rules.d/99-systemd.rules; } | sudo tee /etc/udev/rules.d/99-systemd.rules > /dev/null",
      "if [ -f /lib/udev/rules.d/80-ifupdown.rules ]; then { printf 'SUBSYSTEM==\"net\", KERNEL==\"mnvh-*|mnvx-*|vnm-*\", GOTO=\"kne_ifupdown_end\"\\n'; cat /lib/udev/rules.d/80-ifupdown.rules; printf '\\nLABEL=\"kne_ifupdown_end\"\\n'; } | sudo tee /etc/udev/rules.d/80-ifupdown.rules > /dev/null; fi",
      "sudo udevadm control --reload",
      "sudo mkdir -p /etc/containerd",
      "sudo containerd config default | sudo tee /etc/containerd/config.toml",
      // TODO: config.toml edits should be generated using a TOML parsing library.
      "sudo sed -i 's/^disabled_plugins = \\[\"cri\"\\]/#disabled_plugins = \\[\"cri\"\\]/' /etc/containerd/config.toml",
      "echo \"Setting containerd to use systemd cgroup driver...\"",
      "sudo sed -i 's/SystemdCgroup = false/SystemdCgroup = true/' /etc/containerd/config.toml",
      "echo \"Setting containerd to default to 'kne-external' repo for the sandbox image...\"",
      "sudo sed -i 's/registry.k8s.io/us-west1-docker.pkg.dev\\/kne-external\\/kne/g' /etc/containerd/config.toml",
      "echo \"Configuring containerd registry mirrors...\"",
      "sudo sed -i 's/config_path = .*/config_path = \"\\/etc\\/containerd\\/certs.d\"/' /etc/containerd/config.toml",
      "sudo mkdir -p /etc/containerd/certs.d/registry.k8s.io",
      "echo 'server = \"https://registry.k8s.io\"\n\n[host.\"https://us-west1-docker.pkg.dev/v2/kne-external/kne\"]\n  capabilities = [\"pull\", \"resolve\"]\n  override_path = true' | sudo tee /etc/containerd/certs.d/registry.k8s.io/hosts.toml",
      "sudo systemctl restart containerd",
      "cd $HOME",
      "git clone https://github.com/kubernetes/cloud-provider-gcp.git",
      "cd cloud-provider-gcp",
      "curl --create-dirs -o third_party/licenses/cloud-provider-gcp/LICENSE https://raw.githubusercontent.com/kubernetes/cloud-provider-gcp/master/LICENSE",
      "export PATH=$PATH:/usr/local/go/bin",
      "make auth-provider-gcp-linux-amd64",
      "sudo mkdir -p /etc/kubernetes/bin/",
      # Directory is derived from same commands as in the cloud-provider-gcp Makefile
      "sudo cp release/`git describe --tags --always --dirty | sed 's|.*/||'`/auth-provider-gcp/linux/amd64/auth-provider-gcp /etc/kubernetes/bin/",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Installing kind...",
      "/usr/local/go/bin/go install sigs.k8s.io/kind@v0.32.0",
      "curl --create-dirs -o third_party/licenses/kind/LICENSE https://raw.githubusercontent.com/kubernetes-sigs/kind/main/LICENSE",
      "sudo cp /home/$USER/go/bin/kind /usr/local/bin/",
      "/home/$USER/go/bin/kind version",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Cloning openconfig/kne github repo...",
      "sudo apt-get install git -y",
      "git clone -b ${var.branch_name} https://github.com/openconfig/kne.git",
      "cd kne",
      "PATH=$PATH:/usr/local/go/bin",
      "/home/$USER/go/bin/go-licenses check github.com/openconfig/kne/kne_cli --ignore=$(go list std | awk 'NR > 1 { printf(\",\") } { printf(\"%s\",$0) } END { print \"\" }')",
      "/home/$USER/go/bin/go-licenses save github.com/openconfig/kne/kne_cli --save_path=\"../third_party/licenses/kne_cli\" --ignore=$(go list std | awk 'NR > 1 { printf(\",\") } { printf(\"%s\",$0) } END { print \"\" }')",
      "cd kne_cli",
      "/usr/local/go/bin/go build -o kne",
      "sudo cp kne /usr/local/bin/",
      "cd ../controller/server",
      "/usr/local/go/bin/go build",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Cloning openconfig/ondatra github repo...",
      "git clone https://github.com/openconfig/ondatra.git",
      "cd ondatra",
      "PATH=$PATH:/usr/local/go/bin",
      "/home/$USER/go/bin/go-licenses check github.com/openconfig/ondatra --ignore=$(go list std | awk 'NR > 1 { printf(\",\") } { printf(\"%s\",$0) } END { print \"\" }')",
      "/home/$USER/go/bin/go-licenses save github.com/openconfig/ondatra --save_path=\"../third_party/licenses/ondatra\" --ignore=$(go list std | awk 'NR > 1 { printf(\",\") } { printf(\"%s\",$0) } END { print \"\" }')",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Installing openconfig tools...",
      "sudo apt-get install tree -y",
      "bash -c \"$(curl -sL https://get-gnmic.openconfig.net)\"",
      "bash -c \"$(curl -sL https://get-gribic.kmrd.dev)\"",
      "bash -c \"$(curl -sL https://get-gnoic.kmrd.dev)\"",
    ]
  }

  provisioner "shell" {
    inline = [
      "echo Removing unused libheif1 package and verifying KNE host dependencies...",
      "if dpkg -l libheif1 2>/dev/null | grep -q '^ii'; then sudo apt-get -o DPkg::Lock::Timeout=120 purge -y libheif1; fi",
      "if dpkg -l libheif1 2>/dev/null | grep -q '^ii'; then echo 'ERROR: libheif1 is still installed' >&2; exit 1; fi",
      "echo 'd /tmp/kne 1777 root root -' | sudo tee /etc/tmpfiles.d/kne.conf > /dev/null",
      "sudo systemd-tmpfiles --create /etc/tmpfiles.d/kne.conf",
      "export PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
      "go version && gcc --version && make --version && pcap-config --version",
      "sudo docker version && containerd --version",
      "sudo ovs-vsctl --version && sudo ovs-vswitchd --version && sudo conntrack --version",
      "kubelet --version && kubeadm version -o short && kubectl version --client",
      "test -x /etc/kubernetes/bin/auth-provider-gcp",
      "/usr/local/bin/kind version && /usr/local/bin/kne --help > /dev/null",
      "git --version && tree --version && gnmic version && gribic version && gnoic version",
      "test \"$(stat -c '%u:%g:%a' /tmp/kne)\" = '0:0:1777'",
      "test \"$(sysctl -n net.ipv4.neigh.default.gc_thresh3)\" = '65536' && test \"$(sysctl -n net.ipv6.neigh.default.gc_thresh3)\" = '65536'",
      "test -s /etc/systemd/network/10-kne-unmanaged.network",
      "grep -q 'GOTO=\"net_setup_link_end\"' /etc/udev/rules.d/80-net-setup-link.rules && grep -q 'LABEL=\"net_setup_link_end\"' /etc/udev/rules.d/80-net-setup-link.rules",
      "grep -q 'GOTO=\"systemd_end\"' /etc/udev/rules.d/99-systemd.rules && grep -q 'LABEL=\"systemd_end\"' /etc/udev/rules.d/99-systemd.rules",
      "if [ -f /etc/udev/rules.d/80-ifupdown.rules ]; then grep -q 'GOTO=\"kne_ifupdown_end\"' /etc/udev/rules.d/80-ifupdown.rules && grep -q 'LABEL=\"kne_ifupdown_end\"' /etc/udev/rules.d/80-ifupdown.rules; fi",
      "sudo ip link add mnvh-pkr0 type veth peer name mnvx-pkr0 && sudo udevadm settle",
      "UDEV_OUT=\"$(sudo udevadm test -a add /sys/class/net/mnvh-pkr0 2>&1 || true)\"; sudo ip link del mnvh-pkr0; echo \"$UDEV_OUT\" | grep -q 'INTERFACE=mnvh-pkr0' && ! echo \"$UDEV_OUT\" | grep -qE '\"net_setup_link\"|systemd-sysctl|ifupdown-hotplug|TAGS=.*:systemd:'",
    ]
  }
}
