"""Standard EKS with two managed AL2023 workers and Cilium as the only CNI."""

from urllib.parse import urlparse

from compute import K8S, METADATA, ingress, local, ready, runner
from iam import arn
from lab import remove, wait

GROUP = "gateways"


def start(lab, net, _ubuntu):
    eks = lab.aws.client("eks")
    eks.create_cluster(
        name=lab.name,
        version=K8S,
        roleArn=arn(lab, "cluster"),
        resourcesVpcConfig={
            "subnetIds": net["subnets"],
            "endpointPrivateAccess": True,
            "endpointPublicAccess": True,
            "publicAccessCidrs": [runner()],
        },
        accessConfig={"authenticationMode": "API", "bootstrapClusterCreatorAdminPermissions": True},
        bootstrapSelfManagedAddons=False,
        tags=lab.tags,
    )
    eks.get_waiter("cluster_active").wait(
        name=lab.name, WaiterConfig={"Delay": 15, "MaxAttempts": 80}
    )
    cluster = eks.describe_cluster(name=lab.name)["cluster"]
    ingress(lab, cluster["resourcesVpcConfig"]["clusterSecurityGroupId"])
    template = lab.ec2.create_launch_template(
        LaunchTemplateName=lab.name,
        TagSpecifications=lab.spec("launch-template", "workers"),
        LaunchTemplateData={
            "MetadataOptions": METADATA,
            "TagSpecifications": lab.spec("instance", "worker") + lab.spec("volume", "worker"),
        },
    )["LaunchTemplate"]
    eks.create_nodegroup(
        clusterName=lab.name,
        nodegroupName=GROUP,
        nodeRole=arn(lab, "nodes"),
        scalingConfig={"minSize": 2, "desiredSize": 2, "maxSize": 2},
        subnets=net["subnets"],
        launchTemplate={"id": template["LaunchTemplateId"], "version": "1"},
        instanceTypes=["t3.medium"],
        amiType="AL2023_x86_64_STANDARD",
        tags=lab.tags,
    )
    local(
        "aws",
        "eks",
        "update-kubeconfig",
        "--region",
        lab.aws.region_name,
        "--name",
        lab.name,
        "--kubeconfig",
        lab.path / "kubeconfig",
    )
    # Managed workers cannot become Ready before the CNI is installed.
    return ready(lab, 3), urlparse(cluster["endpoint"]).hostname, 443


def finish(lab):
    eks = lab.aws.client("eks")
    eks.get_waiter("nodegroup_active").wait(
        clusterName=lab.name, nodegroupName=GROUP, WaiterConfig={"Delay": 15, "MaxAttempts": 40}
    )
    eks.create_addon(clusterName=lab.name, addonName="coredns", tags=lab.tags)
    eks.get_waiter("addon_active").wait(
        clusterName=lab.name, addonName="coredns", WaiterConfig={"Delay": 10, "MaxAttempts": 30}
    )


def destroy(lab):
    eks = lab.aws.client("eks")

    def gone():
        try:
            cluster = eks.describe_cluster(name=lab.name)["cluster"]
        except eks.exceptions.ResourceNotFoundException:
            return True
        if not lab.tags.items() <= cluster.get("tags", {}).items():
            raise ValueError("EKS cluster ownership mismatch")
        if cluster["status"] in ("CREATING", "DELETING"):
            return False
        groups = eks.list_nodegroups(clusterName=lab.name)["nodegroups"]
        if groups:
            args = {"clusterName": lab.name, "nodegroupName": GROUP}
            if groups != [GROUP]:
                raise ValueError("Unexpected EKS node group")
            group = eks.describe_nodegroup(**args)["nodegroup"]
            if not lab.tags.items() <= group["tags"].items():
                raise ValueError("EKS node group ownership mismatch")
            if group["status"] != "DELETING":
                remove(eks.delete_nodegroup, **args)
        else:
            remove(eks.delete_cluster, name=lab.name)
        return False

    wait("EKS deletion", gone, timeout=1500, interval=15)


def destroy_templates(lab):
    def templates_gone():
        templates = lab.owned(lab.ec2.describe_launch_templates, "LaunchTemplates")
        for template in templates:
            remove(lab.ec2.delete_launch_template, LaunchTemplateId=template["LaunchTemplateId"])
        return not templates

    wait("EKS launch template deletion", templates_gone)
