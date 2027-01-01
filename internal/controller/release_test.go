package controller_test

import (
	"fmt"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	v1alpha1 "github.com/farther-shore/kubernetes-environments/api/v1alpha1"
	"github.com/farther-shore/kubernetes-environments/internal/controller"
	"github.com/farther-shore/kubernetes-environments/test/fakegit"
)

// waitForSynced waits until the Project's Synced condition is true for a
// reason and says every fragment, and returns the Project's status.
func (p *project) waitForSynced(reason string, fragments ...string) v1alpha1.ProjectStatus {
	p.t.Helper()
	var current v1alpha1.Project
	eventually(p.t, "the Project to say "+strings.Join(fragments, ", "), func() error {
		if err := k8s.Get(ctx, client.ObjectKeyFromObject(p.obj), &current); err != nil {
			return err
		}
		synced := meta.FindStatusCondition(current.Status.Conditions, v1alpha1.ProjectSynced)
		if synced == nil || synced.Reason != reason || !meta.IsStatusConditionTrue(current.Status.Conditions, v1alpha1.ProjectSynced) {
			return fmt.Errorf("Synced = %+v", synced)
		}
		for _, fragment := range fragments {
			if !strings.Contains(synced.Message, fragment) {
				return fmt.Errorf("Synced says %q, not %q", synced.Message, fragment)
			}
		}
		return nil
	})
	return current.Status
}

// staysAt fails if production leaves a commit during a few polls.
func staysAt(t *testing.T, p *project, production, sha string) {
	t.Helper()
	p.sync()
	consistently(t, production+" to stay at commit "+sha[:7], func() error {
		env, err := getEnvironment(production)
		if err != nil {
			return err
		}
		return atCommit(sha)(env)
	})
}

// Production runs the newest published release. A merge deletes the pull
// request's preview and changes nothing in production; a prerelease does
// not either; the next release brings production to its commit.
func TestProductionFollowsTheNewestReleaseAndAMergeAloneChangesNothing(t *testing.T) {
	p := newProject(t, operatorNamespace, "ship", stackYAML(web("web")), nil)
	released := p.state().Branches["main"]
	p.pr(1, stackYAML(web("web"), worker("mailer")))
	p.sync()
	waitForEnvironment(t, "ship-production", atCommit(released))
	waitUntilReady(t, "ship-production")
	preview := waitUntilReady(t, "ship-pr-1")
	p.waitForComment(1, "What this pull request will change in production",
		"Merging does not change production: this goes out with the next release", "`mailer` is added")
	p.waitForStatus(preview.Spec.Commit, controller.StatusPromotion, "success", "the next release adds 1, changes 0 and removes 0 production services")
	if comment := p.comment(1); strings.Contains(comment, "What merging will change") {
		t.Errorf("the comment says merging changes production:\n%s", comment)
	}

	merged, err := git.Merge(owner, p.repo, 1)
	if err != nil {
		t.Fatal(err)
	}
	p.sync()
	waitForNoEnvironment(t, "ship-pr-1")
	staysAt(t, p, "ship-production", released)
	status := p.waitForSynced("Polled", "production is at release v", "commit "+released[:7],
		"main is at commit "+merged[:7]+", which goes out with the next release")
	if status.ObservedProductionSHA != released {
		t.Errorf("observedProductionSHA = %s, want the released commit %s", status.ObservedProductionSHA, released)
	}

	// Not published for everyone: production does not move.
	git.Release(owner, p.repo, fakegit.Release{Tag: "v9-rc.1", Prerelease: true})
	git.Release(owner, p.repo, fakegit.Release{Tag: "v9-draft", Draft: true})
	staysAt(t, p, "ship-production", released)

	tag := p.release()
	p.sync()
	waitForEnvironment(t, "ship-production", atCommit(merged))
	waitForDeployments(t, "ship-production", "web", "mailer")
	status = p.waitForSynced("Polled", "production is at release "+tag+", commit "+merged[:7]+";")
	if synced := meta.FindStatusCondition(status.Conditions, v1alpha1.ProjectSynced); strings.Contains(synced.Message, "next release") {
		t.Errorf("nothing waits for a release, and the Project says %q", synced.Message)
	}
	if status.ObservedProductionSHA != merged {
		t.Errorf("observedProductionSHA = %s, want %s", status.ObservedProductionSHA, merged)
	}
}

// Before the first release there is no production, which is no failure and
// is said plainly. Pull requests get their previews all the same, focused
// ones included, and say that the first release makes production.
func TestBeforeTheFirstReleaseThereIsNoProductionAndPreviewsStillWork(t *testing.T) {
	main := shopStack()
	p := unreleasedProject(t, operatorNamespace, "early", main, func(spec *v1alpha1.ProjectSpec) { spec.Previews.Focused = true })
	head := p.state().Branches["main"]
	p.pr(1, with(main, "apps/web/main.js", "2"))
	p.sync()

	// Judged against the branch it is to be merged into: docs is not affected.
	waitForEnvironment(t, "early-pr-1", skips("docs"))
	preview := waitUntilReady(t, "early-pr-1")
	if got := deployments(t, "early-pr-1"); len(got) != 2 || got["web"] == nil || got["api"] == nil {
		t.Errorf("the preview runs %d services, want web and the api it calls", len(got))
	}
	p.waitForStatus(preview.Spec.Commit, controller.StatusDeploy, "success", "")
	p.waitForComment(1, "**Ready**", "Merging does not change production. There is no production environment yet; the first release creates it")

	status := p.waitForSynced("AwaitingRelease", "there is no production environment yet", "first published release",
		"Publish a release on GitHub, or set spec.production.trigger to Push", "1 pull requests are followed")
	if status.ObservedProductionSHA != "" {
		t.Errorf("observedProductionSHA = %q before anything was released", status.ObservedProductionSHA)
	}
	p.sync()
	consistently(t, "no production before the first release", func() error {
		if _, err := getEnvironment("early-production"); !apierrors.IsNotFound(err) {
			return fmt.Errorf("production is there (%v)", err)
		}
		return nil
	})

	tag := p.release()
	p.sync()
	waitForEnvironment(t, "early-production", atCommit(head))
	waitUntilReady(t, "early-production")
	p.waitForSynced("Polled", "production is at release "+tag+", commit "+head[:7])
	p.waitForComment(1, "Merging does not change production: this goes out with the next release")
}

// A preview that takes its secret values from production says why there
// are none to take while nothing was released.
func TestAPreviewReferringToAnUnreleasedProductionSaysSo(t *testing.T) {
	services := stackYAML(web("web", "    secretEnv: [TOKEN]\n"))
	p := unreleasedProject(t, operatorNamespace, "unborn", services, func(spec *v1alpha1.ProjectSpec) { spec.Previews.Reference = "production" })
	p.pr(1, services)
	p.sync()
	waitForEnvironment(t, "unborn-pr-1", func(env *v1alpha1.Environment) error {
		if text := conditions(env); !strings.Contains(text, "TOKEN") || !strings.Contains(text, "production goes out with the first published release") {
			return fmt.Errorf("conditions: %s", text)
		}
		return nil
	})
}

// The trigger can be changed while the project lives. Push follows the
// branch, so a merge rolls production out. Switching to Release before
// anything was released leaves production where it is; a release then
// decides, also when it is of an older commit; and Push follows the branch
// again.
func TestSwitchingTheTriggerFromPushToReleaseAndBack(t *testing.T) {
	p := unreleasedProject(t, operatorNamespace, "switch", stackYAML(web("web")), func(spec *v1alpha1.ProjectSpec) {
		spec.Production.Trigger = v1alpha1.TriggerPush
	})
	first := p.state().Branches["main"]
	p.pr(1, stackYAML(web("web"), worker("mailer")))
	p.sync()
	waitForEnvironment(t, "switch-production", atCommit(first))
	waitUntilReady(t, "switch-pr-1")
	p.waitForComment(1, "What merging will change in production", "`mailer` is added")

	merged, err := git.Merge(owner, p.repo, 1)
	if err != nil {
		t.Fatal(err)
	}
	p.sync()
	waitForEnvironment(t, "switch-production", atCommit(merged))
	waitForNoEnvironment(t, "switch-pr-1")
	p.waitForSynced("Polled", "production is at commit "+merged[:7]+";")

	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Production.Trigger = v1alpha1.TriggerRelease })
	p.sync() // a changed trigger counts from the next poll
	status := p.waitForSynced("AwaitingRelease", "production stays at commit "+merged[:7]+" until the first release is published")
	if status.ObservedProductionSHA != merged {
		t.Errorf("observedProductionSHA = %s, want the commit production stays on, %s", status.ObservedProductionSHA, merged)
	}
	staysAt(t, p, "switch-production", merged)

	git.Release(owner, p.repo, fakegit.Release{Tag: "v1.0.0", Commit: first})
	p.sync()
	waitForEnvironment(t, "switch-production", atCommit(first))
	p.waitForSynced("Polled", "production is at release v1.0.0, commit "+first[:7], "main is at commit "+merged[:7]+", which goes out with the next release")

	p.update(func(spec *v1alpha1.ProjectSpec) { spec.Production.Trigger = v1alpha1.TriggerPush })
	p.sync()
	waitForEnvironment(t, "switch-production", atCommit(merged))
	p.waitForSynced("Polled", "production is at commit "+merged[:7]+";")
}
