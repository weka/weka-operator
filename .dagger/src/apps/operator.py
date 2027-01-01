import asyncio
from typing import List, Optional

import dagger
from dagger import dag, Container, Directory, Socket, Secret

from containers.builders import build_go_multiple

PLATFORMS = ["linux/amd64", "linux/arm64"]


async def operator_ubi(src: Directory, sock: Socket, gh_token: Optional[Secret] = None,
                       platform: str = "") -> Container:
    """Returns the operator UBI image, optionally for a specific platform. Ships both the operator and the
    weka-capacity dry-run CLI, built together in one pass to reuse the module/build cache."""
    target_os, target_arch = "", ""
    if platform:
        target_os, target_arch = platform.split("/")

    built = await build_go_multiple(
        src, sock, gh_token, cache_deps=False,
        programs={
            "weka-operator": "cmd/manager/main.go",
            # Stripped (-s -w) and trimmed (-trimpath): this binary only ships to be exec'd for a
            # dry-run capacity preview, so debug symbols/build paths aren't needed. The operator
            # binary keeps its symbols (no extra_args) for post-mortem debugging.
            "weka-capacity": {"target": "./cmd/weka-capacity", "extra_args": ["-ldflags", "-s -w", "-trimpath"]},
        },
        go_generate=True, target_os=target_os, target_arch=target_arch,
    )

    base = dag.container(platform=dagger.Platform(platform)) if platform else dag.container()
    return await (
        base
        .from_(await _final_base_image(src))
        .with_file("/licenses/LICENSE", src.file("LICENSE"))
        .with_file("/weka-operator", built.file("/out/weka-operator"))
        .with_file("/weka-capacity", built.file("/out/weka-capacity"))
        .with_user("65532:65532")
        .with_entrypoint(["/weka-operator"])
    )


async def _final_base_image(src: Directory) -> str:
    """The base of image.Dockerfile's final stage, so CI images run on the same pinned base as release images."""
    for line in (await src.file("image.Dockerfile").contents()).splitlines():
        parts = line.split()
        if len(parts) == 4 and parts[0].upper() == "FROM" and parts[2].lower() == "as" and parts[3] == "final":
            return parts[1]
    raise ValueError("image.Dockerfile has no 'FROM <image> as final' stage")


async def _calc_operator_version(src: Directory, version: str = "") -> str:
    if not version:
        digest = await src.digest()
        sha = digest.split(":")[-1]
        version = f"v999.0.0-s{sha[:12]}"
    return version


async def publish_operator(src: Directory, sock: Socket, repository: str, version: str = "",
                           gh_token: Optional[Secret] = None,
                           registry_username: Optional[Secret] = None,
                           registry_password: Optional[Secret] = None) -> str:
    """Build and publish multi-arch operator image (linux/amd64 + linux/arm64)."""
    version = await _calc_operator_version(src, version)

    variants = await asyncio.gather(*[
        operator_ubi(src, sock, gh_token, platform=p)
        for p in PLATFORMS
    ])

    publisher = dag.container()
    if registry_username and registry_password:
        registry_host = repository.split("/")[0]
        username_str = await registry_username.plaintext()
        publisher = publisher.with_registry_auth(registry_host, username_str, registry_password)

    return await publisher.publish(
        f"{repository}:{version}",
        platform_variants=list(variants),
    )


async def publish_operator_helm_chart(src: Directory, sock: Socket, repository: str, version: str = "",
                                      gh_token: Optional[Secret] = None,
                                      helm_username: Optional[Secret] = None,
                                      helm_password: Optional[Secret] = None) -> str:
    from containers.builders import helm_builder_container

    version = await _calc_operator_version(src, version)

    container = (
        (await helm_builder_container(sock, gh_token))
        .with_directory("/src", src)
        .with_workdir("/src")
        .with_exec(["sh", "-ec", f"""
    rm -f charts/weka-operator-*.tgz
    make generate
    make rbac
    make crd
    make chart VERSION={version}
        """])
    )

    if helm_username and helm_password:
        registry_host = repository.split("/")[0]
        container = (
            container
            .with_secret_variable("HELM_USERNAME", helm_username)
            .with_secret_variable("HELM_PASSWORD", helm_password)
            .with_exec(["sh", "-ec", f"""
        helm registry login {registry_host} -u "$HELM_USERNAME" -p "$HELM_PASSWORD"
            """])
        )

    await (
        container
        .with_exec(["sh", "-ec", f"""
        CHART=$(ls charts/weka-operator-*.tgz)
        helm push "$CHART" oci://{repository}
"""])
        .stdout()
    )
    return f"{repository}/weka-operator:{version}"


async def install_helm_chart(image: str, kubeconfig: dagger.Secret, operator_repo: str,
                            values_file: dagger.File | None = None,
                            helm_username: Optional[Secret] = None,
                            helm_password: Optional[Secret] = None) -> str:
    from containers.builders import helm_runner_container
    repo, _, version = image.rpartition(":")

    # TODO: Add pre-load?
    cont = await (
        (await helm_runner_container())
    )
    if values_file is not None:
        cont = cont.with_file("/values.yaml", values_file)

    if helm_username and helm_password:
        registry_host = repo.split("/")[0]
        cont = (
            cont
            .with_secret_variable("HELM_USERNAME", helm_username)
            .with_secret_variable("HELM_PASSWORD", helm_password)
            .with_exec(["sh", "-ec", f"""
        helm registry login {registry_host} -u "$HELM_USERNAME" -p "$HELM_PASSWORD"
            """])
        )

    return await (cont
                  .with_mounted_secret("/kubeconfig", kubeconfig)
                  # helm pull to install crds from crd directory
                  .with_env_variable("KUBECONFIG", "/kubeconfig")
                  .with_exec(["sh", "-ec", f"""
        helm show crds oci://{repo} --version {version} | kubectl apply --server-side --force-conflicts -f -
        """
                              ])
                  .with_exec(["sh", "-ec", f"""
        helm upgrade --install weka-operator oci://{repo} --namespace weka-operator-system \
            --version {version} \
            --create-namespace \
            --set image.repository={operator_repo} \
        {"--values /values.yaml" if values_file is not None else ""}
         """])
                  .stdout()
                  )
