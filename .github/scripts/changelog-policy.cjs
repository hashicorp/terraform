// Return the contributor-facing warning, or null when no warning is needed.
function warningFor(labels, files, version) {
  if (labels.includes("skip-changelog-check")) {
    return null;
  }
  if (files.includes("CHANGELOG.md") && !files.includes("version/VERSION")) {
    return "Please don't edit CHANGELOG.md manually. Use `npx changie new` to create a changelog entry.";
  }
  if (labels.includes("dependencies")) {
    return null;
  }

  const entries = files.filter((path) =>
    /^\.changes\/[^/]+\/[^/]+\.yaml$/.test(path),
  );
  if (labels.includes("no-changelog-needed")) {
    return entries.length
      ? "Please remove either the 'no-changelog-needed' label or the changelog entry from this PR."
      : null;
  }

  const versions = [version.trim().split(".").slice(0, 2).join(".")];
  for (const label of labels) {
    const match = /^(\d+\.\d+)-backport$/.exec(label);

    if (match) {
      versions.push(match[1]);
    }
  }
  versions.sort((a, b) => {
    const [am, an] = a.split(".").map(Number);
    const [bm, bn] = b.split(".").map(Number);
    return am - bm || an - bn;
  });

  const dir = `.changes/v${versions[0]}/`;
  if (!entries.some((path) => path.startsWith(dir))) {
    return `Please add a changelog entry in \`${dir}\`, or discuss the release target with your reviewer. If no entry is needed, add the 'no-changelog-needed' label.`;
  }

  if (entries.some((path) => !path.startsWith(dir))) {
    return `Please keep the changelog entry in \`${dir}\` and remove entries for other versions.`;
  }

  return null;
}

async function evaluate(github, repo, pr) {
  const labels = pr.labels.map((label) => label.name);
  if (labels.includes("skip-changelog-check")) {
    return null;
  }

  const files = await github.paginate(github.rest.pulls.listFiles, {
    ...repo,
    pull_number: pr.number,
    per_page: 100,
  });
  // GitHub caps this endpoint at 3000 files. Don't publish a verdict on partial data.
  if (files.length !== pr.changed_files) {
    throw new Error(
      "Incomplete PR file list; retry the check or review manually.",
    );
  }
  const { data } = await github.rest.repos.getContent({
    ...repo,
    ref: pr.base.sha,
    path: "version/VERSION",
  });
  const paths = files.flatMap((file) =>
    file.previous_filename
      ? [file.previous_filename, file.filename]
      : [file.filename],
  );

  return warningFor(
    labels,
    paths,
    Buffer.from(data.content, "base64").toString("utf8"),
  );
}

module.exports = { warningFor, evaluate };
