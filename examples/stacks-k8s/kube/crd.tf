resource "kubernetes_manifest" "crd_widgets" {
  manifest = {
    apiVersion = "apiextensions.k8s.io/v1"
    kind       = "CustomResourceDefinition"
    metadata = {
      name = "widgets.example.com"
    }
    spec = {
      group = "example.com"
      names = {
        kind     = "Widget"
        plural   = "widgets"
        singular = "widget"
      }
      scope = "Namespaced"
      versions = [
        {
          name    = "v1"
          served  = true
          storage = true
          additionalPrinterColumns = [
            {
              name     = "Message"
              type     = "string"
              jsonPath = ".spec.message"
            },
          ]
          schema = {
            openAPIV3Schema = {
              type = "object"
              properties = {
                spec = {
                  type = "object"
                  properties = {
                    message = {
                      type = "string"
                    }
                  }
                  required = ["message"]
                }
              }
              required = ["spec"]
            }
          }
        },
      ]
    }
  }
}
