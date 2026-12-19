Feature: Built-in steps

  Scenario: The health endpoint answers
    When I send a GET request to "/health"
    Then the response status is 200
    And the response header "Content-Type" is "application/json"
    And the response body matches:
      """json
      { "ok": true }
      """

  Scenario: Matchers check the shape of a response
    Given the request header "Authorization" is "Bearer secret"
    When I send a POST request to "/orders" with:
      """json
      { "customer": "Grace-{{ uid }}", "sku": "pen", "qty": 2 }
      """
    Then the response status is 201
    And the response body matches:
      """json
      {
        "id": "{{ regex('^ord-[0-9]+$') }}",
        "customer": "{{ check(_.startsWith('Grace-')) }}",
        "total": "{{ gte(300) }}",
        "status": "pending",
        "cancelled_at": "{{ absent() }}"
      }
      """
