/*
Copyright 2024 Nokia.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package eventhandler

import (
	"context"

	"github.com/henderiw/logger/log"
	invv1 "github.com/sdcio/config-server/apis/inv/v1"
	"github.com/sdcio/config-server/pkg/reconcilers/ctrlconfig"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type SecretForSchemaEventHandler struct {
	Client         client.Client
	ControllerName string
}

// Create enqueues a request
func (r *SecretForSchemaEventHandler) Create(ctx context.Context, evt event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	r.add(ctx, evt.Object, q)
}

// Create enqueues a request
func (r *SecretForSchemaEventHandler) Update(ctx context.Context, evt event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	r.add(ctx, evt.ObjectOld, q)
	r.add(ctx, evt.ObjectNew, q)
}

// Create enqueues a request
func (r *SecretForSchemaEventHandler) Delete(ctx context.Context, evt event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	r.add(ctx, evt.Object, q)
}

// Create enqueues a request
func (r *SecretForSchemaEventHandler) Generic(ctx context.Context, evt event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
	r.add(ctx, evt.Object, q)
}

func (r *SecretForSchemaEventHandler) add(ctx context.Context, obj runtime.Object, queue adder) {
	secret, ok := obj.(*corev1.Secret)
	if !ok {
		return
	}
	ctx = ctrlconfig.InitContext(ctx, r.ControllerName, types.NamespacedName{Namespace: "secret-event", Name: secret.GetName()})
	log := log.FromContext(ctx)

	// credentials are resolved in the schema namespace, so only schemas in
	// the secret namespace can reference it
	schemaList := &invv1.SchemaList{}
	if err := r.Client.List(ctx, schemaList, client.InNamespace(secret.GetNamespace())); err != nil {
		log.Error("cannot list object", "error", err)
		return
	}

	// A secret can be shared by many schemas (e.g. one git credential for all
	// versions of a vendor), so every schema that references it is requeued.
	// The credential is resolved in the schema's namespace, so only schemas in
	// the secret's namespace can be affected.
	for _, schema := range schemaList.Items {
		if schema.GetNamespace() != secret.GetNamespace() {
			continue
		}
		for _, repo := range schema.Spec.Repositories {
			if repo.Credentials == secret.GetName() {
				key := types.NamespacedName{
					Name:      schema.GetName(),
					Namespace: schema.GetNamespace(),
				}
				log.Debug("event requeue", "key", key.String())
				queue.Add(reconcile.Request{NamespacedName: key})
				break // schema is queued once; continue with the next schema
			}
		}
	}
}
