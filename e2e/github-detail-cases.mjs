import assert from "node:assert/strict";

const at = "2026-07-01T00:00:00Z";
const sha = "abcdef1234567890abcdef1234567890abcdef12";

function check(name, status, conclusion, workflow, runNumber, extra = {}) {
  return {
    __typename: "CheckRun",
    name,
    status,
    conclusion,
    startedAt: at,
    completedAt: at,
    detailsUrl: null,
    isRequired: false,
    checkSuite: {
      workflowRun: {
        event: "pull_request",
        runNumber,
        workflow: { id: workflow, name: workflow },
      },
    },
    ...extra,
  };
}

export function detailCore(repo) {
  const pr = repo.pullRequest;
  if (pr?.number !== 7371) return;
  repo.viewerPermission = "WRITE";
  Object.assign(pr, {
    state: "OPEN",
    isCrossRepository: true,
    viewerDidAuthor: true,
    additions: 42,
    deletions: 5,
    changedFiles: 9,
    body: "A change\n\n正文",
    headRepositoryOwner: { __typename: "User", login: "owner" },
    headRepository: { viewerPermission: "ADMIN", nameWithOwner: "owner/fork" },
    headRef: { id: "H" },
    author: {
      __typename: "User",
      id: "me",
      login: "author",
      name: " Author ",
      avatarUrl: "",
    },
    autoMergeRequest: { mergeMethod: "SQUASH" },
    mergeQueueRemovals: {
      nodes: [
        {
          __typename: "RemovedFromMergeQueueEvent",
          id: "R",
          createdAt: at,
          reason: " expired ",
        },
      ],
    },
    labels: {
      nodes: [null, { name: " urgent ", color: "f00", description: null }],
    },
    reviewRequests: {
      nodes: [
        {
          requestedReviewer: {
            __typename: "Team",
            slug: "ci",
            combinedSlug: "org/ci",
            teamName: "CI",
            teamAvatarUrl: null,
          },
        },
        { requestedReviewer: { __typename: "Bot", login: "review-bot" } },
      ],
    },
    commits: {
      nodes: [
        {
          commit: {
            statusCheckRollup: {
              contexts: {
                pageInfo: { hasNextPage: true, endCursor: "detail-after" },
                nodes: [
                  check("build", "COMPLETED", "SUCCESS", "alpha", 2),
                  check("old matrix", "COMPLETED", "CANCELLED", "alpha", 1),
                  check(
                    "branch protection",
                    "COMPLETED",
                    "CANCELLED",
                    "alpha",
                    1,
                    { isRequired: true },
                  ),
                  check("build", "IN_PROGRESS", null, "beta", 2, {
                    detailsUrl:
                      "https://github.com/Org/Repo/actions/runs/81/job/2",
                  }),
                ],
              },
            },
          },
        },
      ],
    },
  });
}

export function detailResponse(scenario, req, res, json) {
  if (scenario !== "detailRich") return false;
  const op = json?.operationName;
  const send = (v) => {
    res.writeHead(200, {
      "content-type": op
        ? "application/graphql-response+json"
        : "application/json",
    });
    res.end(JSON.stringify(v));
    return true;
  };
  if (op === "PullRequestCheckContexts")
    return send({
      data: {
        repository: {
          pullRequest: {
            headRefOid: sha,
            commits: {
              nodes: [
                {
                  commit: {
                    statusCheckRollup: {
                      contexts: {
                        pageInfo: { hasNextPage: false, endCursor: "last" },
                        nodes: [
                          check("build", "COMPLETED", "FAILURE", "alpha", 3),
                          {
                            __typename: "StatusContext",
                            context: "coverage",
                            state: "SUCCESS",
                            targetUrl: null,
                            createdAt: at,
                            description: " passed ",
                            isRequired: true,
                          },
                        ],
                      },
                    },
                  },
                },
              ],
            },
          },
        },
      },
    });
  if (op === "PullRequestHeads")
    return send({
      data: {
        repository: {
          pullRequests: {
            nodes: [
              {
                number: 7371,
                headRefOid: sha,
                isCrossRepository: true,
                headRepositoryOwner: { __typename: "User", login: "owner" },
              },
            ],
            pageInfo: { hasNextPage: false, endCursor: null },
          },
        },
      },
    });
  if (req.url.includes("/actions/runs?")) {
    const rows = req.url.includes("action_required")
      ? [
          { id: 83, name: "approval", pull_requests: [{ number: 7371 }] },
          { id: 84, name: "unrelated", pull_requests: [{ number: 710 }] },
        ]
      : [
          { id: 81, name: "duplicate", status: "in_progress" },
          { id: 82, name: null, status: "waiting" },
          { id: 85, name: "finished", status: "completed" },
        ];
    return send({ workflow_runs: rows });
  }
  return false;
}

export async function detailCases({ capture, seen, setScenario, repo, c }) {
  const read = async (label, number, method = "detail", fields = {}) => {
    const result = await capture(
      "detail " + label,
      { number, ...fields },
      method,
    );
    const value = result.value;
    if (value?.workspaceRoot !== undefined) {
      assert.equal(value.workspaceRoot, repo);
      value.workspaceRoot = "<checkout>";
    }
    // The viewer and PR read run concurrently, as do the workflow reads.
    const observation = seen["detail " + label];
    observation.calls.sort((a, b) => a[0].localeCompare(b[0]));
    return value;
  };
  const observed = (v) => {
    assert.ok(Number.isSafeInteger(v.observedAt));
    const at = v.observedAt;
    v.observedAt = "<observation>";
    return at;
  };
  try {
    setScenario("detailRich");
    const v = await read("rich", 7371);
    const first = observed(v);
    assert.equal(v.workflowApprovalsRequired, 1);
    assert.deepEqual(
      v.checks.map((c) => c.name),
      [
        "alpha / build",
        "branch protection",
        "beta / build",
        "coverage",
        "Workflow run 82",
        "approval",
      ],
    );
    const same = await read("strict warm", 7371, "detail", {
      allowStale: false,
    });
    const original = observed(same);
    assert.equal(first, original);
    assert.deepEqual(v, same);
    const checks = await read("warm checks", 7371, "checks");
    assert.equal(observed(checks), original);
    assert.equal(checks.workflowApprovalsRequired, 1);
    await read("warm preview", 7371, "preview");
    const stats = await read("warm stats", 7371, "listStats", {
      refs: [{ projectId: "local", repository: "Org/Repo", number: 7371 }],
    });
    assert.equal(stats.stats[0].additions, 42);
    for (const method of [
      "strict warm",
      "warm checks",
      "warm preview",
      "warm stats",
    ])
      assert.equal(seen["detail " + method].calls.length, 0);
    let number = 7390;
    for (const scenario of [
      "open",
      "openFork",
      "openUnavailable",
      "pageRepeat",
      "pageMoved",
      "partialRef",
      "hiddenReviewers",
      "badCore",
      "missingPR",
    ]) {
      setScenario(scenario);
      const v = await read(scenario, ++number, "detail", { allowStale: false });
      if (v) observed(v);
    }
    setScenario("");
    await read("large ref", 2147483648);
    const cold = await read("cold checks", 7501, "checks");
    observed(cold);
    const after = await read("after checks", 7501);
    observed(after);
    const invalidated = await c.call("pullRequests.invalidate", {
      reference: { projectId: "local", repository: "Org/Repo", number: 7501 },
    });
    assert.equal(invalidated._tag, "Success");
    observed(await read("after invalidation", 7501));
  } finally {
    setScenario("");
  }
}
