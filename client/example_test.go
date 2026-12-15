package client_test

import (
	"context"
	"fmt"
	"os"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/client"
)

// Grant, then check at least as fresh as the grant, so the check sees it.
func Example() {
	ctx := context.Background()
	c := client.New("http://localhost:8080", os.Getenv("TUPL_KEY"))
	tok, err := c.Grant(ctx, tupl.User("alice").As("editor").On("document", "readme"))
	if err != nil {
		fmt.Println(tupl.CodeOf(err), err)
		return
	}
	ok, err := c.Using(tupl.AtLeast(tok)).Check(ctx, tupl.User("alice").Can("edit").On("document", "readme"))
	fmt.Println(ok, err)
}

// The same code runs embedded or against a server.
func Example_either() {
	var z tupl.API = client.New("http://localhost:8080", os.Getenv("TUPL_KEY"))
	for id, err := range z.Lookup(context.Background(), tupl.User("alice").Can("view").All("document")) {
		if err != nil {
			fmt.Println(err)
			break
		}
		fmt.Println(id)
	}
}
