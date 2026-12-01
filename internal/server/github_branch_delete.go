package server

import "context"

func (r githubDiscussionRequest) deletePullBranch(ctx context.Context, ref object) error {
	refused := func(message string) error {
		return githubPROperationError(r.operation, "runAction", githubError("GitHubBranchDeletionRefusedError", message))
	}
	view, err := r.graph(ctx, "PullRequestBranchToDelete", ref)
	if err != nil {
		return err
	}
	pr := asObject(asObject(view["repository"])["pullRequest"])
	if pr == nil {
		return githubPROperationError(r.operation, "runAction", commentNotFound())
	}
	number := jsJSON(ref["number"])
	if pr["state"] == "OPEN" {
		return refused("Close or merge pull request #" + number + " before deleting its source branch.")
	}
	missing := "GitHub did not report a complete source branch for pull request #" + number + "."
	unsafe := "The source branch is a default or base branch and cannot be deleted here."
	repo, name, sha := str(asObject(pr["headRepository"]), "id"), rawString(pr, "headRefName"), rawString(pr, "headRefOid")
	if repo == "" || name == "" || sha == "" {
		return refused(missing)
	}
	if name == pr["baseRefName"] {
		return refused(unsafe)
	}
	path := "refs/heads/" + name
	source, err := r.graph(ctx, "PullRequestSourceBranch", object{"repositoryId": repo, "ref": path})
	if err != nil {
		return err
	}
	node := asObject(source["node"])
	if node["__typename"] != "Repository" {
		return refused(missing)
	}
	current := asObject(node["ref"])
	if current == nil {
		return nil
	}
	def := asObject(node["defaultBranchRef"])
	if def == nil || def["name"] == name {
		return refused(unsafe)
	}
	if asObject(current["target"])["oid"] != sha {
		return refused("The source branch has new commits and was not deleted.")
	}
	update := object{"name": path, "beforeOid": sha, "afterOid": "0000000000000000000000000000000000000000"}
	return r.write(ctx, "DeletePullRequestBranch", object{"input": object{"repositoryId": repo, "refUpdates": []object{update}}})
}
