# Overview: ncPTX addition

A newer Juniper native container, called ncPTX has been added to the cPTX product line.
This native container is provided to Google and is not released publicly.

## How to: verify and use the services on ncPTX

This example shows how to verify and use the gRPC services on the ncPTX running in the KNE cluster.
Prerequisite: follow the KNE docs [docs/README.md](https://github.com/openconfig/kne/tree/main/docs) to bring up a cluster using the KNE config `ncptx-ixia.pb.txt`.
This example config shows how to connect 3 of ncPTX's channelized ports with 3 of containerized ixia's (otg) ports.
Following this example a ncPTX can be connected to another ncPTX or any other container supported by KNE.

```bash
ncPTX                    otg
----                    ---
et-0/0/1:0 (eth13) <--> eth1
et-0/0/2:0 (eth21) <--> eth2
et-0/0/3:0 (eth29) <--> eth3

```

## Get into ncPTX and check the status of gRPC services

The example topology used was ./kne/examples/juniper/ncptx/ncptx-ixia.pb.txt.
Once the KNE cluster is up, check details on the k8s services and pods and get into ncPTX by launching cli.
Take a note of k8s external ip and outside port (from `ncptx-ixia.pb.txt`) for dialing gRPC services.

```bash
$ kubectl get pods -A
NAMESPACE                        NAME                     READY   STATUS    RESTARTS   AGE
ixia-c                           ncptx                    1/1     Running   0          90m
ixia-c                           otg-controller           2/2     Running   0          90m
-- snip --

$ kubectl get services -A
NAMESPACE          NAME                                   TYPE           CLUSTER-IP      EXTERNAL-IP   PORT(S)                                        AGE
default            kubernetes                             ClusterIP      10.96.0.1       <none>        443/TCP                                        131m
ixia-c             service-gnmi-otg-controller            LoadBalancer   10.96.112.87    172.18.0.51   50051:30662/TCP                                97m
ixia-c             service-grpc-otg-controller            LoadBalancer   10.96.152.125   172.18.0.52   40051:30559/TCP                                97m
ixia-c             service-https-otg-controller           LoadBalancer   10.96.190.167   172.18.0.53   8443:30549/TCP                                 97m
ixia-c             service-ncptx                          LoadBalancer   10.96.177.152   172.18.0.50   22/TCP,443/TCP,9339/TCP,9340/TCP,9559/TCP      97m

$ kubectl exec -it -n <NAMESPACE> ncptx -- cli
$ kubectl exec -it -n ixia-c ncptx -- cli
root@ncptx>
```

## Check the status of gRPC services

Check the status of gRPC services

```bash
root@ncptx> show system connections |match 61525
tcp6       0      0 128.0.0.4:61525         :::*                    LISTEN      2495/jsd
tcp6       0      0 128.0.0.4:61525         :::*                    LISTEN      2495/jsd

root@ncptx>
```

## Dial gNMI service using external service ip and outside port

```bash
$ gnmic -a 172.18.0.50:9339 -u root -p Google123 capabilities --skip-verify
gNMI version: 0.7.0
supported models:
  - ietf-yang-metadata, IETF NETMOD (NETCONF Data Modeling Language) Working Group, 2016-08-05
  - junos-configuration-metadata, Juniper Networks, Inc., 2021-09-01
  - junos-rpc-mvrp, Juniper Networks, Inc., 2026-01-01

-- snip --

$ gnmic -a 172.18.0.50:9339 -u root -p 'Google123' --encoding json   subscribe --path "/system/state/hostname" --mode once --skip-verify
{
  "source": "172.18.0.50:9339",
  "subscription-name": "default-1797286625",
  "timestamp": 1797286630689773785,
  "time": "2026-12-14T14:17:10.689773785-08:00",
  "prefix": "openconfig:/",
  "updates": [
    {
      "Path": "system/state/hostname",
      "values": {
        "system/state/hostname": ""
      }
    }
  ],
  "extensions": [
    {
      "Ext": {
        "RegisteredExt": {
          "id": 1,
          "msg": "CgNyZTAQ//8DIgtzZW5zb3JfMTAwMCoXL3N5c3RlbS9zdGF0ZS9ob3N0bmFtZS8yFy9zeXN0ZW0vc3RhdGUvaG9zdG5hbWUvOhpyZTAvZWhtZC9laG1kX3NoYXJlZF9zdGFja0CAgEBgoaqGtac0"
        }
      }
    }
  ]
}
{
  "sync-response": true
}

```

## Dial gNOI service using external service ip and outside port

```bash
root@UB-BX:~# gnoic -a 172.18.0.50:9339 --skip-verify -u root -p Google123 file stat --path /etc/config/junos-factory.conf
+------------------+--------------------------------+---------------------------+------------+------------+------+
|   Target Name    |              Path              |       LastModified        |    Perm    |   Umask    | Size |
+------------------+--------------------------------+---------------------------+------------+------------+------+
| 172.18.0.50:9339 | /etc/config/junos-factory.conf | 1969-12-31T16:00:00-08:00 | -rw-r--r-- | -----w--w- | 155  |
+------------------+--------------------------------+---------------------------+------------+------------+------+
```

## Dial gRIBI service using external service ip and outside port

```bash
$ gribic -a 172.18.0.50:9340 -u root -p 'Google123' --skip-verify \
  get --ns default --aft ipv4
INFO[0000] target 172.18.0.50:9340: final get response: entry:{network_instance:"DEFAULT" ipv4:{prefix:"198.51.100.0/24" ipv4_entry:{next_hop_group:{value:42}}} rib_status:PROGRAMMED} entry:{network_instance:"DEFAULT" ipv4:{prefix:"203.0.113.1/32" ipv4_entry:{next_hop_group:{value:52}}} rib_status:PROGRAMMED}
INFO[0000] got 1 results
INFO[0000] "172.18.0.50:9340":
entry: {
  network_instance: "DEFAULT"
  ipv4: {
    prefix: "198.51.100.0/24"
    ipv4_entry: {
      next_hop_group: {
        value: 42
      }
    }
  }
  rib_status: PROGRAMMED
}
entry: {
  network_instance: "DEFAULT"
  ipv4: {
    prefix: "203.0.113.1/32"
    ipv4_entry: {
      next_hop_group: {
        value: 52
      }
    }
  }
  rib_status: PROGRAMMED
}

```

## Notes

- ncPTX simulates two different hardware PTX single chassis platforms:
  PTX10002-36QDD supports 36 unchannelized or 288 channelized interfaces.
  PTX10001-36MR supports 12 unchannelized or 72 channelized interfaces. It is the older generation product.

- ncPTX configures itself as PTX10002-36QDD if the textproto file in featureprofiles or KNE has specified
  the following env stanza. Otherwise the PTX10001-36MR personality is configured.

  ```textproto
  env: {
      key: "CPTX_COSIM"
      value: "BX"
  }
  ```

- By default ncPTX uses channelized mode in KNE.
- To start ncPTX in unchannelized mode, provide the following env stanza in the textproto in featureprofiles or KNE:

  ```textproto
  env: {
      key: "CPTX_CHANNELIZED"
      value: "0"
  }
  ```

- The Juniper CLI notation for channelized interfaces has a ":" followed by the channel number. For example, et-0/0/0:0 denotes channel 0 in et-0/0/0 interface.

- The new KNE juniper.go automatically maps the ethN Linux interfaces to their corresponding "et-" CLI interface for both channelized and unchannelized PTX10002 and PTX10001.

- The following go test output shows the eth to "et-" mappings for all flavors of ncPTX. Run it from the top level KNE directory once you have git cloned the KNE repo:

  ```bash
  go test -v ./topo/node/juniper -run '^TestMapEthInterfaceToJuniperPort$' -count=1
  ```

- The entire interface mapping is shown below:

### ncPTX BX channelized

| eth Linux Interface | Juniper CLI Interface |
| ------------------- | --------------------- |
| `eth5`              | `et-0/0/0:0`          |
| `eth6`              | `et-0/0/0:1`          |
| `eth7`              | `et-0/0/0:2`          |
| `eth8`              | `et-0/0/0:3`          |
| `eth9`              | `et-0/0/0:4`          |
| `eth10`             | `et-0/0/0:5`          |
| `eth11`             | `et-0/0/0:6`          |
| `eth12`             | `et-0/0/0:7`          |
| `eth13`             | `et-0/0/1:0`          |
| `eth14`             | `et-0/0/1:1`          |
| `eth15`             | `et-0/0/1:2`          |
| `eth16`             | `et-0/0/1:3`          |
| `eth17`             | `et-0/0/1:4`          |
| `eth18`             | `et-0/0/1:5`          |
| `eth19`             | `et-0/0/1:6`          |
| `eth20`             | `et-0/0/1:7`          |
| `eth21`             | `et-0/0/2:0`          |
| `eth22`             | `et-0/0/2:1`          |
| `eth23`             | `et-0/0/2:2`          |
| `eth24`             | `et-0/0/2:3`          |
| `eth25`             | `et-0/0/2:4`          |
| `eth26`             | `et-0/0/2:5`          |
| `eth27`             | `et-0/0/2:6`          |
| `eth28`             | `et-0/0/2:7`          |
| `eth29`             | `et-0/0/3:0`          |
| `eth30`             | `et-0/0/3:1`          |
| `eth31`             | `et-0/0/3:2`          |
| `eth32`             | `et-0/0/3:3`          |
| `eth33`             | `et-0/0/3:4`          |
| `eth34`             | `et-0/0/3:5`          |
| `eth35`             | `et-0/0/3:6`          |
| `eth36`             | `et-0/0/3:7`          |
| `eth37`             | `et-0/0/4:0`          |
| `eth38`             | `et-0/0/4:1`          |
| `eth39`             | `et-0/0/4:2`          |
| `eth40`             | `et-0/0/4:3`          |
| `eth41`             | `et-0/0/4:4`          |
| `eth42`             | `et-0/0/4:5`          |
| `eth43`             | `et-0/0/4:6`          |
| `eth44`             | `et-0/0/4:7`          |
| `eth45`             | `et-0/0/5:0`          |
| `eth46`             | `et-0/0/5:1`          |
| `eth47`             | `et-0/0/5:2`          |
| `eth48`             | `et-0/0/5:3`          |
| `eth49`             | `et-0/0/5:4`          |
| `eth50`             | `et-0/0/5:5`          |
| `eth51`             | `et-0/0/5:6`          |
| `eth52`             | `et-0/0/5:7`          |
| `eth53`             | `et-0/0/6:0`          |
| `eth54`             | `et-0/0/6:1`          |
| `eth55`             | `et-0/0/6:2`          |
| `eth56`             | `et-0/0/6:3`          |
| `eth57`             | `et-0/0/6:4`          |
| `eth58`             | `et-0/0/6:5`          |
| `eth59`             | `et-0/0/6:6`          |
| `eth60`             | `et-0/0/6:7`          |
| `eth61`             | `et-0/0/7:0`          |
| `eth62`             | `et-0/0/7:1`          |
| `eth63`             | `et-0/0/7:2`          |
| `eth64`             | `et-0/0/7:3`          |
| `eth65`             | `et-0/0/7:4`          |
| `eth66`             | `et-0/0/7:5`          |
| `eth67`             | `et-0/0/7:6`          |
| `eth68`             | `et-0/0/7:7`          |
| `eth69`             | `et-0/0/8:0`          |
| `eth70`             | `et-0/0/8:1`          |
| `eth71`             | `et-0/0/8:2`          |
| `eth72`             | `et-0/0/8:3`          |
| `eth73`             | `et-0/0/8:4`          |
| `eth74`             | `et-0/0/8:5`          |
| `eth75`             | `et-0/0/8:6`          |
| `eth76`             | `et-0/0/8:7`          |
| `eth77`             | `et-0/0/9:0`          |
| `eth78`             | `et-0/0/9:1`          |
| `eth79`             | `et-0/0/9:2`          |
| `eth80`             | `et-0/0/9:3`          |
| `eth81`             | `et-0/0/9:4`          |
| `eth82`             | `et-0/0/9:5`          |
| `eth83`             | `et-0/0/9:6`          |
| `eth84`             | `et-0/0/9:7`          |
| `eth85`             | `et-0/0/10:0`         |
| `eth86`             | `et-0/0/10:1`         |
| `eth87`             | `et-0/0/10:2`         |
| `eth88`             | `et-0/0/10:3`         |
| `eth89`             | `et-0/0/10:4`         |
| `eth90`             | `et-0/0/10:5`         |
| `eth91`             | `et-0/0/10:6`         |
| `eth92`             | `et-0/0/10:7`         |
| `eth93`             | `et-0/0/11:0`         |
| `eth94`             | `et-0/0/11:1`         |
| `eth95`             | `et-0/0/11:2`         |
| `eth96`             | `et-0/0/11:3`         |
| `eth97`             | `et-0/0/11:4`         |
| `eth98`             | `et-0/0/11:5`         |
| `eth99`             | `et-0/0/11:6`         |
| `eth100`            | `et-0/0/11:7`         |
| `eth101`            | `et-0/0/12:0`         |
| `eth102`            | `et-0/0/12:1`         |
| `eth103`            | `et-0/0/12:2`         |
| `eth104`            | `et-0/0/12:3`         |
| `eth105`            | `et-0/0/12:4`         |
| `eth106`            | `et-0/0/12:5`         |
| `eth107`            | `et-0/0/12:6`         |
| `eth108`            | `et-0/0/12:7`         |
| `eth109`            | `et-0/0/13:0`         |
| `eth110`            | `et-0/0/13:1`         |
| `eth111`            | `et-0/0/13:2`         |
| `eth112`            | `et-0/0/13:3`         |
| `eth113`            | `et-0/0/13:4`         |
| `eth114`            | `et-0/0/13:5`         |
| `eth115`            | `et-0/0/13:6`         |
| `eth116`            | `et-0/0/13:7`         |
| `eth117`            | `et-0/0/14:0`         |
| `eth118`            | `et-0/0/14:1`         |
| `eth119`            | `et-0/0/14:2`         |
| `eth120`            | `et-0/0/14:3`         |
| `eth121`            | `et-0/0/14:4`         |
| `eth122`            | `et-0/0/14:5`         |
| `eth123`            | `et-0/0/14:6`         |
| `eth124`            | `et-0/0/14:7`         |
| `eth125`            | `et-0/0/15:0`         |
| `eth126`            | `et-0/0/15:1`         |
| `eth127`            | `et-0/0/15:2`         |
| `eth128`            | `et-0/0/15:3`         |
| `eth129`            | `et-0/0/15:4`         |
| `eth130`            | `et-0/0/15:5`         |
| `eth131`            | `et-0/0/15:6`         |
| `eth132`            | `et-0/0/15:7`         |
| `eth133`            | `et-0/0/16:0`         |
| `eth134`            | `et-0/0/16:1`         |
| `eth135`            | `et-0/0/16:2`         |
| `eth136`            | `et-0/0/16:3`         |
| `eth137`            | `et-0/0/16:4`         |
| `eth138`            | `et-0/0/16:5`         |
| `eth139`            | `et-0/0/16:6`         |
| `eth140`            | `et-0/0/16:7`         |
| `eth141`            | `et-0/0/17:0`         |
| `eth142`            | `et-0/0/17:1`         |
| `eth143`            | `et-0/0/17:2`         |
| `eth144`            | `et-0/0/17:3`         |
| `eth145`            | `et-0/0/17:4`         |
| `eth146`            | `et-0/0/17:5`         |
| `eth147`            | `et-0/0/17:6`         |
| `eth148`            | `et-0/0/17:7`         |
| `eth149`            | `et-0/0/18:0`         |
| `eth150`            | `et-0/0/18:1`         |
| `eth151`            | `et-0/0/18:2`         |
| `eth152`            | `et-0/0/18:3`         |
| `eth153`            | `et-0/0/18:4`         |
| `eth154`            | `et-0/0/18:5`         |
| `eth155`            | `et-0/0/18:6`         |
| `eth156`            | `et-0/0/18:7`         |
| `eth157`            | `et-0/0/19:0`         |
| `eth158`            | `et-0/0/19:1`         |
| `eth159`            | `et-0/0/19:2`         |
| `eth160`            | `et-0/0/19:3`         |
| `eth161`            | `et-0/0/19:4`         |
| `eth162`            | `et-0/0/19:5`         |
| `eth163`            | `et-0/0/19:6`         |
| `eth164`            | `et-0/0/19:7`         |
| `eth165`            | `et-0/0/20:0`         |
| `eth166`            | `et-0/0/20:1`         |
| `eth167`            | `et-0/0/20:2`         |
| `eth168`            | `et-0/0/20:3`         |
| `eth169`            | `et-0/0/20:4`         |
| `eth170`            | `et-0/0/20:5`         |
| `eth171`            | `et-0/0/20:6`         |
| `eth172`            | `et-0/0/20:7`         |
| `eth173`            | `et-0/0/21:0`         |
| `eth174`            | `et-0/0/21:1`         |
| `eth175`            | `et-0/0/21:2`         |
| `eth176`            | `et-0/0/21:3`         |
| `eth177`            | `et-0/0/21:4`         |
| `eth178`            | `et-0/0/21:5`         |
| `eth179`            | `et-0/0/21:6`         |
| `eth180`            | `et-0/0/21:7`         |
| `eth181`            | `et-0/0/22:0`         |
| `eth182`            | `et-0/0/22:1`         |
| `eth183`            | `et-0/0/22:2`         |
| `eth184`            | `et-0/0/22:3`         |
| `eth185`            | `et-0/0/22:4`         |
| `eth186`            | `et-0/0/22:5`         |
| `eth187`            | `et-0/0/22:6`         |
| `eth188`            | `et-0/0/22:7`         |
| `eth189`            | `et-0/0/23:0`         |
| `eth190`            | `et-0/0/23:1`         |
| `eth191`            | `et-0/0/23:2`         |
| `eth192`            | `et-0/0/23:3`         |
| `eth193`            | `et-0/0/23:4`         |
| `eth194`            | `et-0/0/23:5`         |
| `eth195`            | `et-0/0/23:6`         |
| `eth196`            | `et-0/0/23:7`         |
| `eth197`            | `et-0/0/24:0`         |
| `eth198`            | `et-0/0/24:1`         |
| `eth199`            | `et-0/0/24:2`         |
| `eth200`            | `et-0/0/24:3`         |
| `eth201`            | `et-0/0/24:4`         |
| `eth202`            | `et-0/0/24:5`         |
| `eth203`            | `et-0/0/24:6`         |
| `eth204`            | `et-0/0/24:7`         |
| `eth205`            | `et-0/0/25:0`         |
| `eth206`            | `et-0/0/25:1`         |
| `eth207`            | `et-0/0/25:2`         |
| `eth208`            | `et-0/0/25:3`         |
| `eth209`            | `et-0/0/25:4`         |
| `eth210`            | `et-0/0/25:5`         |
| `eth211`            | `et-0/0/25:6`         |
| `eth212`            | `et-0/0/25:7`         |
| `eth213`            | `et-0/0/26:0`         |
| `eth214`            | `et-0/0/26:1`         |
| `eth215`            | `et-0/0/26:2`         |
| `eth216`            | `et-0/0/26:3`         |
| `eth217`            | `et-0/0/26:4`         |
| `eth218`            | `et-0/0/26:5`         |
| `eth219`            | `et-0/0/26:6`         |
| `eth220`            | `et-0/0/26:7`         |
| `eth221`            | `et-0/0/27:0`         |
| `eth222`            | `et-0/0/27:1`         |
| `eth223`            | `et-0/0/27:2`         |
| `eth224`            | `et-0/0/27:3`         |
| `eth225`            | `et-0/0/27:4`         |
| `eth226`            | `et-0/0/27:5`         |
| `eth227`            | `et-0/0/27:6`         |
| `eth228`            | `et-0/0/27:7`         |
| `eth229`            | `et-0/0/28:0`         |
| `eth230`            | `et-0/0/28:1`         |
| `eth231`            | `et-0/0/28:2`         |
| `eth232`            | `et-0/0/28:3`         |
| `eth233`            | `et-0/0/28:4`         |
| `eth234`            | `et-0/0/28:5`         |
| `eth235`            | `et-0/0/28:6`         |
| `eth236`            | `et-0/0/28:7`         |
| `eth237`            | `et-0/0/29:0`         |
| `eth238`            | `et-0/0/29:1`         |
| `eth239`            | `et-0/0/29:2`         |
| `eth240`            | `et-0/0/29:3`         |
| `eth241`            | `et-0/0/29:4`         |
| `eth242`            | `et-0/0/29:5`         |
| `eth243`            | `et-0/0/29:6`         |
| `eth244`            | `et-0/0/29:7`         |
| `eth245`            | `et-0/0/30:0`         |
| `eth246`            | `et-0/0/30:1`         |
| `eth247`            | `et-0/0/30:2`         |
| `eth248`            | `et-0/0/30:3`         |
| `eth249`            | `et-0/0/30:4`         |
| `eth250`            | `et-0/0/30:5`         |
| `eth251`            | `et-0/0/30:6`         |
| `eth252`            | `et-0/0/30:7`         |
| `eth253`            | `et-0/0/31:0`         |
| `eth254`            | `et-0/0/31:1`         |
| `eth255`            | `et-0/0/31:2`         |
| `eth256`            | `et-0/0/31:3`         |
| `eth257`            | `et-0/0/31:4`         |
| `eth258`            | `et-0/0/31:5`         |
| `eth259`            | `et-0/0/31:6`         |
| `eth260`            | `et-0/0/31:7`         |
| `eth261`            | `et-0/0/32:0`         |
| `eth262`            | `et-0/0/32:1`         |
| `eth263`            | `et-0/0/32:2`         |
| `eth264`            | `et-0/0/32:3`         |
| `eth265`            | `et-0/0/32:4`         |
| `eth266`            | `et-0/0/32:5`         |
| `eth267`            | `et-0/0/32:6`         |
| `eth268`            | `et-0/0/32:7`         |
| `eth269`            | `et-0/0/33:0`         |
| `eth270`            | `et-0/0/33:1`         |
| `eth271`            | `et-0/0/33:2`         |
| `eth272`            | `et-0/0/33:3`         |
| `eth273`            | `et-0/0/33:4`         |
| `eth274`            | `et-0/0/33:5`         |
| `eth275`            | `et-0/0/33:6`         |
| `eth276`            | `et-0/0/33:7`         |
| `eth277`            | `et-0/0/34:0`         |
| `eth278`            | `et-0/0/34:1`         |
| `eth279`            | `et-0/0/34:2`         |
| `eth280`            | `et-0/0/34:3`         |
| `eth281`            | `et-0/0/34:4`         |
| `eth282`            | `et-0/0/34:5`         |
| `eth283`            | `et-0/0/34:6`         |
| `eth284`            | `et-0/0/34:7`         |
| `eth285`            | `et-0/0/35:0`         |
| `eth286`            | `et-0/0/35:1`         |
| `eth287`            | `et-0/0/35:2`         |
| `eth288`            | `et-0/0/35:3`         |
| `eth289`            | `et-0/0/35:4`         |
| `eth290`            | `et-0/0/35:5`         |
| `eth291`            | `et-0/0/35:6`         |
| `eth292`            | `et-0/0/35:7`         |

### ncPTX BX unchannelized

| eth Linux Interface | Juniper CLI Interface |
| ------------------- | --------------------- |
| `eth5`              | `et-0/0/0`            |
| `eth6`              | `et-0/0/1`            |
| `eth7`              | `et-0/0/2`            |
| `eth8`              | `et-0/0/3`            |
| `eth9`              | `et-0/0/4`            |
| `eth10`             | `et-0/0/5`            |
| `eth11`             | `et-0/0/6`            |
| `eth12`             | `et-0/0/7`            |
| `eth13`             | `et-0/0/8`            |
| `eth14`             | `et-0/0/9`            |
| `eth15`             | `et-0/0/10`           |
| `eth16`             | `et-0/0/11`           |
| `eth17`             | `et-0/0/12`           |
| `eth18`             | `et-0/0/13`           |
| `eth19`             | `et-0/0/14`           |
| `eth20`             | `et-0/0/15`           |
| `eth21`             | `et-0/0/16`           |
| `eth22`             | `et-0/0/17`           |
| `eth23`             | `et-0/0/18`           |
| `eth24`             | `et-0/0/19`           |
| `eth25`             | `et-0/0/20`           |
| `eth26`             | `et-0/0/21`           |
| `eth27`             | `et-0/0/22`           |
| `eth28`             | `et-0/0/23`           |
| `eth29`             | `et-0/0/24`           |
| `eth30`             | `et-0/0/25`           |
| `eth31`             | `et-0/0/26`           |
| `eth32`             | `et-0/0/27`           |
| `eth33`             | `et-0/0/28`           |
| `eth34`             | `et-0/0/29`           |
| `eth35`             | `et-0/0/30`           |
| `eth36`             | `et-0/0/31`           |
| `eth37`             | `et-0/0/32`           |
| `eth38`             | `et-0/0/33`           |
| `eth39`             | `et-0/0/34`           |
| `eth40`             | `et-0/0/35`           |

### ncPTX BT channelized

| eth Linux Interface | Juniper CLI Interface |
| ------------------- | --------------------- |
| `eth5`              | `et-0/0/0:0`          |
| `eth6`              | `et-0/0/0:1`          |
| `eth7`              | `et-0/0/0:2`          |
| `eth8`              | `et-0/0/0:3`          |
| `eth9`              | `et-0/0/0:4`          |
| `eth10`             | `et-0/0/0:5`          |
| `eth11`             | `et-0/0/0:6`          |
| `eth12`             | `et-0/0/0:7`          |
| `eth13`             | `et-0/0/1:0`          |
| `eth14`             | `et-0/0/1:1`          |
| `eth15`             | `et-0/0/1:2`          |
| `eth16`             | `et-0/0/1:3`          |
| `eth17`             | `et-0/0/1:4`          |
| `eth18`             | `et-0/0/1:5`          |
| `eth19`             | `et-0/0/1:6`          |
| `eth20`             | `et-0/0/1:7`          |
| `eth21`             | `et-0/0/2:0`          |
| `eth22`             | `et-0/0/2:1`          |
| `eth23`             | `et-0/0/2:2`          |
| `eth24`             | `et-0/0/2:3`          |
| `eth25`             | `et-0/0/2:4`          |
| `eth26`             | `et-0/0/2:5`          |
| `eth27`             | `et-0/0/2:6`          |
| `eth28`             | `et-0/0/2:7`          |
| `eth29`             | `et-0/0/3:0`          |
| `eth30`             | `et-0/0/3:1`          |
| `eth31`             | `et-0/0/3:2`          |
| `eth32`             | `et-0/0/3:3`          |
| `eth33`             | `et-0/0/3:4`          |
| `eth34`             | `et-0/0/3:5`          |
| `eth35`             | `et-0/0/3:6`          |
| `eth36`             | `et-0/0/3:7`          |
| `eth37`             | `et-0/0/4:0`          |
| `eth38`             | `et-0/0/4:1`          |
| `eth39`             | `et-0/0/4:2`          |
| `eth40`             | `et-0/0/4:3`          |
| `eth41`             | `et-0/0/6:0`          |
| `eth42`             | `et-0/0/6:1`          |
| `eth43`             | `et-0/0/6:2`          |
| `eth44`             | `et-0/0/6:3`          |
| `eth45`             | `et-0/0/8:0`          |
| `eth46`             | `et-0/0/8:1`          |
| `eth47`             | `et-0/0/8:2`          |
| `eth48`             | `et-0/0/8:3`          |
| `eth49`             | `et-0/0/8:4`          |
| `eth50`             | `et-0/0/8:5`          |
| `eth51`             | `et-0/0/8:6`          |
| `eth52`             | `et-0/0/8:7`          |
| `eth53`             | `et-0/0/9:0`          |
| `eth54`             | `et-0/0/9:1`          |
| `eth55`             | `et-0/0/9:2`          |
| `eth56`             | `et-0/0/9:3`          |
| `eth57`             | `et-0/0/9:4`          |
| `eth58`             | `et-0/0/9:5`          |
| `eth59`             | `et-0/0/9:6`          |
| `eth60`             | `et-0/0/9:7`          |
| `eth61`             | `et-0/0/10:0`         |
| `eth62`             | `et-0/0/10:1`         |
| `eth63`             | `et-0/0/10:2`         |
| `eth64`             | `et-0/0/10:3`         |
| `eth65`             | `et-0/0/10:4`         |
| `eth66`             | `et-0/0/10:5`         |
| `eth67`             | `et-0/0/10:6`         |
| `eth68`             | `et-0/0/10:7`         |
| `eth69`             | `et-0/0/11:0`         |
| `eth70`             | `et-0/0/11:1`         |
| `eth71`             | `et-0/0/11:2`         |
| `eth72`             | `et-0/0/11:3`         |
| `eth73`             | `et-0/0/11:4`         |
| `eth74`             | `et-0/0/11:5`         |
| `eth75`             | `et-0/0/11:6`         |
| `eth76`             | `et-0/0/11:7`         |

### ncPTX BT unchannelized

| eth Linux Interface | Juniper CLI Interface |
| ------------------- | --------------------- |
| `eth5`              | `et-0/0/0`            |
| `eth6`              | `et-0/0/1`            |
| `eth7`              | `et-0/0/2`            |
| `eth8`              | `et-0/0/3`            |
| `eth9`              | `et-0/0/4`            |
| `eth10`             | `et-0/0/5`            |
| `eth11`             | `et-0/0/6`            |
| `eth12`             | `et-0/0/7`            |
| `eth13`             | `et-0/0/8`            |
| `eth14`             | `et-0/0/9`            |
| `eth15`             | `et-0/0/10`           |
| `eth16`             | `et-0/0/11`           |

- Pass gRPC client option `-skip-verify` as only self-signed TLS certificates are configured as of today.
