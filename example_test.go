package zbar_test

import (
	"context"
	"fmt"

	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/datastore/memory"
)

func Example() {
	ctx := context.Background()
	z := zbar.New(memory.New())
	_, err := z.WriteSchema(ctx, `
		definition user {}

		definition folder {
			relation viewer: user
			permission view = viewer
		}

		definition document {
			relation parent: folder
			relation editor: user
			relation banned: user
			permission edit = editor
			permission view = (edit + parent->view) - banned
		}`)
	if err != nil {
		panic(err)
	}
	_, err = z.Grant(ctx,
		zbar.User("alice").As("editor").On("document", "readme"),
		zbar.User("bob").As("viewer").On("folder", "docs"),
		zbar.Object("folder", "docs").As("parent").On("document", "readme"),
	)
	if err != nil {
		panic(err)
	}
	for _, who := range []string{"alice", "bob", "carol"} {
		ok, err := z.Check(ctx, zbar.User(who).Can("view").On("document", "readme"))
		fmt.Println(who, ok, err)
	}
	_, exp, _ := z.Explain(ctx, zbar.User("bob").Can("view").On("document", "readme"))
	fmt.Print(exp)
	// Output:
	// alice true <nil>
	// bob true <nil>
	// carol false <nil>
	// ✓ document:readme#view = (edit + parent->view) - banned
	//   ✓ (edit + parent->view) - banned
	//     ✓ edit + parent->view
	//       ✓ parent->view
	//         ✓ document:readme#parent@folder:docs
	//           ✓ folder:docs#view = viewer
	//             ✓ folder:docs#viewer
	//               ✓ folder:docs#viewer@user:bob
	//     ✗ document:readme#banned (no relationship grants user:bob)
}

// Remove an owner only if the account keeps one: the condition is checked
// against the state the write produces, in the same transaction.
func ExampleEnsure() {
	ctx := context.Background()
	z := zbar.New(memory.New())
	if _, err := z.WriteSchema(ctx, "definition user {}\ndefinition account { relation owner: user }"); err != nil {
		panic(err)
	}
	owner := func(id string) zbar.Relationship { return zbar.User(id).As("owner").On("account", "acme") }
	if _, err := z.Grant(ctx, owner("alice"), owner("bob")); err != nil {
		panic(err)
	}
	keep := zbar.Ensure(zbar.Match("account", "acme", "owner"))
	_, err := z.Write(ctx, zbar.Delete(owner("alice")), keep)
	fmt.Println(err)
	_, err = z.Write(ctx, zbar.Delete(owner("bob")), keep)
	fmt.Println(err)
	// Output:
	// <nil>
	// postcondition 0 failed: a relationship must match {resource_type=account resource_id=acme relation=owner}
}
